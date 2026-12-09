/*
Copyright 2023-2026 Red Hat, Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	uberzap "go.uber.org/zap"
	uberzapcore "go.uber.org/zap/zapcore"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	compv1alpha1 "github.com/konflux-ci/application-api/api/konflux/v1alpha1"
	compapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	irv1alpha1 "github.com/konflux-ci/image-controller/api/konflux/v1alpha1"
	imagerepositoryv1alpha1 "github.com/konflux-ci/image-controller/api/v1alpha1" // remove after fully migrated to new group
	controllers "github.com/konflux-ci/image-controller/internal/controller"
	controllermetrics "github.com/konflux-ci/image-controller/pkg/metrics"
	"github.com/konflux-ci/image-controller/pkg/quay"
	// +kubebuilder:scaffold:imports
)

const (
	QuaySecretMountPointEnvVarName       = "QUAY_SECRET_MOUNT_POINT" // #nosec G101
	QuayApiUrlEnvVarName                 = "QUAY_API_URL"
	QuayOrgEnvVarName                    = "QUAY_ORG"
	QuayTokenEnvVarName                  = "QUAY_TOKEN"
	QuayAdditionalCAEnvVarName           = "QUAY_ADDITIONAL_CA"
	QuayImageDefaultVisibilityEnvVarName = "QUAY_IMAGE_DEFAULT_VISIBILITY"

	// Default mount point of k8s secret with Quay configuration for the operator.
	// Could be changed by setting QUAY_SECRET_MOUNT_POINT environment variable.
	DefaultQuaySecretMountPoint string = "/workspace"
	// Fields of the k8s secret:
	QuayApiFileName string = "quayapiurl"
	/* #nosec it's the path to the token, not the token itself */
	QuayTokenFileName string = "quaytoken"
	QuayOrgFileName   string = "organization"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(compapiv1alpha1.AddToScheme(scheme)) // remove after fully migrated to new group
	utilruntime.Must(compv1alpha1.AddToScheme(scheme))
	utilruntime.Must(imagerepositoryv1alpha1.AddToScheme(scheme)) // remove after fully migrated to new group
	utilruntime.Must(irv1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

func main() {
	var metricsAddr string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var oidcIdentitiesFile string
	var disableLongLivedRobotSecrets bool
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	flag.StringVar(&oidcIdentitiesFile, "oidc-identities-file", "",
		"Path to a YAML file of OIDC issuers, subject templates, and audiences. "+
			"An empty path or an empty file configures no robot federation.")
	flag.BoolVar(&disableLongLivedRobotSecrets, "disable-long-lived-robot-secrets", false,
		"Skip creating and updating dockerconfigjson robot secrets and skip linking them to service accounts. "+
			"Existing secrets are left in place. Federated robots are still created when identities are configured.")
	zapOpts := zap.Options{
		TimeEncoder: uberzapcore.ISO8601TimeEncoder,
		ZapOpts:     []uberzap.Option{uberzap.WithCaller(true)},
	}
	zapOpts.BindFlags(flag.CommandLine)
	klog.InitFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))
	klog.SetLogger(setupLog)

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	webhookServer := webhook.NewServer(webhook.Options{
		TLSOpts: tlsOpts,
	})

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.19.0/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.19.0/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	clientOpts := client.Options{
		Cache: &client.CacheOptions{
			DisableFor: getCacheExcludedObjectsTypes(),
		},
	}

	// The values are set according to
	// https://github.com/openshift/enhancements/blob/master/CONVENTIONS.md#handling-kube-apiserver-disruption
	leaseDuration := 137 * time.Second
	renewDeadline := 107 * time.Second
	retryPeriod := 26 * time.Second
	var syncPeriod time.Duration

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		// disable periodic all objects requeue by passing 0 time
		Cache:                  cache.Options{SyncPeriod: &syncPeriod},
		Client:                 clientOpts,
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "ed4c18c3.appstudio.redhat.com",
		LeaseDuration:          &leaseDuration,
		RenewDeadline:          &renewDeadline,
		RetryPeriod:            &retryPeriod,
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	quayApiUrl, quayOrganization, buildQuayClientFunc, quayImageDefaultVisibility, err := readQuayConfig()
	if err != nil {
		setupLog.Error(err, "failed to read Quay config")
		os.Exit(2)
	}
	quayHost, err := getQuayHost(quayApiUrl)
	if err != nil {
		setupLog.Error(err, "unable to obtain Quay host from API URL: "+quayApiUrl)
		os.Exit(2)
	}
	setupLog.Info(fmt.Sprintf("Quay host: %s", quayHost))
	setupLog.Info(fmt.Sprintf("Quay API URL: %s", quayApiUrl))
	setupLog.Info(fmt.Sprintf("Quay Org: %s", quayOrganization))
	setupLog.Info(fmt.Sprintf("Quay Image Default Visibility: %s", quayImageDefaultVisibility))

	oidcIdentities, err := controllers.LoadOIDCIdentities(oidcIdentitiesFile)
	if err != nil {
		setupLog.Error(err, "failed to read OIDC identities")
		os.Exit(2)
	}
	oidcSettings := &controllers.OIDCSettings{}
	oidcSettings.SetIdentities(oidcIdentities)
	oidcSettings.SetDisableLongLivedRobotSecrets(disableLongLivedRobotSecrets)
	setupLog.Info("OIDC robot federation", "identities", len(oidcIdentities), "disableLongLivedRobotSecrets", disableLongLivedRobotSecrets)

	if err = (&controllers.ComponentReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Controller")
		os.Exit(1)
	}

	if err = (&controllers.ImageRepositoryReconciler{
		Client:                     mgr.GetClient(),
		Scheme:                     mgr.GetScheme(),
		BuildQuayClient:            buildQuayClientFunc,
		QuayHost:                   quayHost,
		QuayOrganization:           quayOrganization,
		QuayImageDefaultVisibility: quayImageDefaultVisibility,
		OIDC:                       oidcSettings,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ImageRepository")
		os.Exit(1)
	}

	if err = (&controllers.ApplicationPullSecretCreator{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Application")
		os.Exit(1)
	}

	//+kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	ctx := ctrl.SetupSignalHandler()
	quayProbe, err := controllermetrics.NewQuayAvailabilityProbe(ctx, buildQuayClientFunc, quayOrganization)
	if err != nil {
		setupLog.Error(err, "unable to register quay availability probe")
		os.Exit(1)
	}
	imageControllerMetrics := controllermetrics.NewImageControllerMetrics([]controllermetrics.AvailabilityProbe{quayProbe})
	if err := imageControllerMetrics.InitMetrics(metrics.Registry); err != nil {
		setupLog.Error(err, "unable to initialize metrics")
		os.Exit(1)
	}
	imageControllerMetrics.StartMetrics(ctx, time.Minute)

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

func getCacheExcludedObjectsTypes() []client.Object {
	return []client.Object{
		&imagerepositoryv1alpha1.ImageRepository{}, // remove after fully migrated to new group
		&irv1alpha1.ImageRepository{},
		&corev1.Secret{},
		&corev1.ConfigMap{},
	}
}

// readConfig reads single operator config value (e.g. quay token).
// The config value is taken from the given environment variable or file (usually the mounted secret).
// If both specified and present environment variable takes precedence.
func readConfig(envVarName string, path string) (string, error) {
	configValue := ""
	if envVarName != "" {
		if val, exists := os.LookupEnv(envVarName); exists {
			configValue = val
		}
	}

	if configValue == "" && path != "" {
		// There is no user-controlled input that could cause path traversal.
		// The path is constructed filepath.Join(mountPoint, QuayApiFileName),
		// where mountPoint is either a default constant or an environment variable.
		// #nosec G703
		fileInfo, err := os.Stat(path) // nolint:gosec
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// No config provided
				return "", nil
			}
			return "", fmt.Errorf("unable to stat %s: %w", path, err)
		}
		if fileInfo.IsDir() {
			return "", fmt.Errorf("%s is a directory", path)
		}
		/* #nosec we are sure the input path is clean */
		if val, err := os.ReadFile(path); err != nil {
			return "", fmt.Errorf("unable to read %s: %w", path, err)
		} else {
			configValue = string(val)
		}
	}

	return strings.TrimSpace(configValue), nil
}

// readQuayConfig reads operator Quay configuration.
// Returns error if failed to read a config value or required config is not set.
func readQuayConfig() (apiUrl, org string, buildQuayClientFunc func() (quay.QuayService, error), imageDefaultVisibility string, err error) {
	mountPoint := os.Getenv(QuaySecretMountPointEnvVarName)
	if mountPoint == "" {
		mountPoint = DefaultQuaySecretMountPoint
	}

	quayApiFilePath := filepath.Join(mountPoint, QuayApiFileName)
	apiUrl, err = readConfig(QuayApiUrlEnvVarName, quayApiFilePath)
	if err != nil {
		err = fmt.Errorf("unable to read Quay API URL: %w", err)
		return
	}
	if apiUrl == "" {
		// Quay API URL is not set, fall back to default
		apiUrl = "https://quay.io/api/v1"
	}

	quayOrgPath := filepath.Join(mountPoint, QuayOrgFileName)
	org, err = readConfig(QuayOrgEnvVarName, quayOrgPath)
	if err != nil {
		err = fmt.Errorf("unable to read Quay Org: %w", err)
		return
	}
	if org == "" {
		err = errors.New("Quay Org is not set")
		return
	}

	quayHttpClient, err := buildQuayHttpClient()
	if err != nil {
		err = fmt.Errorf("unable to build Quay http client: %w", err)
		return
	}
	quayTokenPath := filepath.Join(mountPoint, QuayTokenFileName)
	// Read the token for the first time, to make sure it is set.
	token, err := readConfig(QuayTokenEnvVarName, quayTokenPath)
	if err != nil {
		err = fmt.Errorf("unable to read quay token: %w", err)
		return
	}
	if token == "" {
		err = errors.New("Quay token is not provided")
		return
	}
	// Create function that re-reads the token to support token rotation without operator restart.
	buildQuayClientFunc = func() (quay.QuayService, error) {
		token, err := readConfig(QuayTokenEnvVarName, quayTokenPath)
		if err != nil {
			return nil, fmt.Errorf("unable to get quay token: %w", err)
		}
		if token == "" {
			return nil, errors.New("Quay token is not provided")
		}
		quayClient := quay.NewQuayClient(quayHttpClient, token, apiUrl)
		return quayClient, nil
	}
	// reads the default image visibility defaults to public if not set or invalid
	imageDefaultVisibility = strings.ToLower(os.Getenv(QuayImageDefaultVisibilityEnvVarName))
	if imageDefaultVisibility != "private" {
		imageDefaultVisibility = "public"
	}
	return
}

// buildQuayHttpClient creates an http client with optional custom CA certificates.
// If the QUAY_ADDITIONAL_CA environment variable is set, it reads the CA certificate
// from the specified file path and adds it to the system CA pool.
func buildQuayHttpClient() (*http.Client, error) {
	transport := &http.Transport{}

	// Check if additional CA certificate path is provided
	caCertPath := os.Getenv(QuayAdditionalCAEnvVarName)
	if caCertPath != "" {
		setupLog.Info(fmt.Sprintf("Loading additional CA certificate from: %s", caCertPath))

		// Read the CA certificate file.
		// caCertPath is defined via corresponding environment variable, no user input allowed.
		// #nosec G703 G304
		caCert, err := os.ReadFile(caCertPath) // nolint:gosec
		if err != nil {
			return nil, fmt.Errorf("failed to read CA certificate from %s: %w", caCertPath, err)
		}

		// Get the system CA pool
		caCertPool, err := x509.SystemCertPool()
		if err != nil {
			setupLog.Info("Failed to load system cert pool, creating new cert pool")
			caCertPool = x509.NewCertPool()
		}

		// Append the additional CA certificate
		if ok := caCertPool.AppendCertsFromPEM(caCert); !ok {
			return nil, fmt.Errorf("failed to append CA certificate from %s", caCertPath)
		}

		// Configure TLS with the custom CA pool
		transport.TLSClientConfig = &tls.Config{
			RootCAs:    caCertPool,
			MinVersion: tls.VersionTLS12,
		}

		setupLog.Info("Additional CA certificate loaded successfully")
	}

	return &http.Client{
		Transport: transport,
		Timeout:   time.Minute,
	}, nil
}

// getQuayHost takes quay API URL and returns the host (domain and port if present).
// Examples:
//
//	https://my-domain.net:1234/api/v1 -> my-domain.net:1234
//	https://quay.io/api/v1 -> quay.io
func getQuayHost(quayApiUrl string) (string, error) {
	parsedUrl, err := url.Parse(quayApiUrl)
	if err != nil {
		return "", fmt.Errorf("failed to parse Quay API URL: %s: %w", quayApiUrl, err)
	}

	quayHost := parsedUrl.Host
	if quayHost == "" {
		return "", fmt.Errorf("failed to get host from Quay API URL: %s", quayApiUrl)
	}
	return quayHost, nil
}

#!/bin/bash

set -euo pipefail

load_envs() {
    local konflux_ci_secrets_file="/usr/local/konflux-ci-secrets"
    local konflux_infra_secrets_file="/usr/local/konflux-test-infra"

    declare -A config_envs=(
        [ENABLE_SCHEDULING_ON_MASTER_NODES]="false"
        [EC_DISABLE_DOWNLOAD_SERVICE]="true"
        [DEFAULT_QUAY_ORG]="redhat-appstudio-qe"
        [UNREGISTER_PAC]="true"
        [OCI_STORAGE_USERNAME]="$(jq -r '."quay-username"' ${konflux_infra_secrets_file}/oci-storage)"
        [OCI_STORAGE_TOKEN]="$(jq -r '."quay-token"' ${konflux_infra_secrets_file}/oci-storage)"
    )

    declare -A load_envs_from_file=(
        [DEFAULT_QUAY_ORG_TOKEN]="${konflux_ci_secrets_file}/default-quay-org-token"
        [QUAY_TOKEN]="${konflux_ci_secrets_file}/quay-token"
        [QUAY_OAUTH_USER]="${konflux_ci_secrets_file}/quay-oauth-user"
        [QUAY_OAUTH_TOKEN]="${konflux_ci_secrets_file}/quay-oauth-token"
        [DOCKER_IO_AUTH]="${konflux_ci_secrets_file}/docker_io"
        [E2E_PAC_GITHUB_APP_ID]="${konflux_ci_secrets_file}/pac-github-app-id"
        [E2E_PAC_GITHUB_APP_PRIVATE_KEY]="${konflux_ci_secrets_file}/pac-github-app-private-key"
        [PAC_GITHUB_APP_WEBHOOK_SECRET]="${konflux_ci_secrets_file}/pac-github-app-webhook-secret"
        [SMEE_CHANNEL]="${konflux_ci_secrets_file}/smee-channel"
    )

    for var in "${!config_envs[@]}"; do
        export "$var"="${config_envs[$var]}"
    done

    for var in "${!load_envs_from_file[@]}"; do
        local file="${load_envs_from_file[$var]}"
        if [[ -f "$file" ]]; then
            export "$var"="$(<"$file")"
        else
            log "WARN" "Secret file for $var not found at $file"
        fi
    done
}

post_actions() {
    local exit_code=$?

    if [[ "$exit_code" == "124" ]]; then
        printf "\n\n" | tee -a "${ARTIFACT_DIR}/e2e-tests.log"
        log "ERROR" "The process for running tests timed out after $E2E_TIMEOUT" | tee -a "${ARTIFACT_DIR}/e2e-tests.log"
    fi

    exit "$exit_code"
}

trap post_actions EXIT

load_envs

log "INFO" "Enabling OIDC federation on image-controller"
/bin/bash /workspace/source/e2e-tests/scripts/enable-oidc-federation.sh

log "INFO" "Running image-controller e2e tests with label filter: image-controller"

cd /workspace/source/e2e-tests

go install github.com/onsi/ginkgo/v2/ginkgo

# image-controller includes oidc-federation specs once identities are mounted.
timeout "$E2E_TIMEOUT" ginkgo \
    -v \
    --no-color \
    --output-interceptor-mode=none \
    --timeout=90m \
    --fail-on-empty \
    --label-filter="image-controller" \
    --junit-report=e2e-report.xml \
    --output-dir="${ARTIFACT_DIR}" \
    ./tests/ \
    2>&1 | tee "${ARTIFACT_DIR}/e2e-tests.log"

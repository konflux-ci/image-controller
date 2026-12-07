package e2e

import (
	"regexp"
	"strings"
	"testing"
)

func TestFederatedRobotShortNameMatchesPlan(t *testing.T) {
	const repoPath = "image-controller-tenant/image-controller"
	const issuerA = "https://oidc.hub-a.example.com"
	const issuerB = "https://oidc.hub-b.example.com"

	pushA := federatedRobotShortName(repoPath, issuerA, false)
	pullA := federatedRobotShortName(repoPath, issuerA, true)
	pushB := federatedRobotShortName(repoPath, issuerB, false)
	pushSlash := federatedRobotShortName(repoPath, issuerA+"/", false)

	if pushA != "k8f892bb4ea_69631aa9e7d29c9f2ca2" {
		t.Fatalf("hub A push robot = %s", pushA)
	}
	if len(pushA) != 32 {
		t.Fatalf("push robot length = %d, want 32", len(pushA))
	}
	if pullA != pushA+"_pull" {
		t.Fatalf("hub A pull robot = %s", pullA)
	}
	if pushB != "k8dd674e216_69631aa9e7d29c9f2ca2" {
		t.Fatalf("hub B push robot = %s", pushB)
	}
	if !strings.HasPrefix(pushSlash, "k32279f031f_") {
		t.Fatalf("trailing-slash issuer robot = %s, want prefix k32279f031f_", pushSlash)
	}
	namePattern := regexp.MustCompile(`^[a-z][a-z0-9_]{1,254}$`)
	if !namePattern.MatchString(pushA) || !namePattern.MatchString(pullA) {
		t.Fatalf("robot names must match Quay short name pattern: %s %s", pushA, pullA)
	}
}

func TestApplicationPullRobotScopeDoesNotCollideWithRepoPath(t *testing.T) {
	scope := applicationPullRobotScope("image-controller-tenant", "image-controller")
	if scope != "application\nimage-controller-tenant\nimage-controller" {
		t.Fatalf("scope = %q", scope)
	}
	repoPath := "image-controller-tenant/image-controller"
	issuer := "https://oidc.hub-a.example.com"
	if federatedRobotShortName(scope, issuer, true) == federatedRobotShortName(repoPath, issuer, true) {
		t.Fatal("application pull robot must not collide with repository pull robot")
	}
}

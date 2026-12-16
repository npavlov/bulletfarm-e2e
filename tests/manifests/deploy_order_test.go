package manifests

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The release order: audit's migration and rollout are complete before the
// new expenses build is applied, because an older audit build refuses an
// event type it does not know and the outbox then parks the event for good.

const (
	kubectlPrefix = "--context stub-context -n expense-platform-local "

	applyAllButExpenses = "apply -k GEN -l app.kubernetes.io/name!=expenses"
	applyEverything     = "apply -k GEN"
	waitAuditMigrate    = "wait --for=condition=complete job/audit-migrate --timeout=7s"
	waitAuditRollout    = "rollout status deployment/audit --timeout=7s"
)

var releaseOrder = []string{
	"delete job -l expense-platform/job=setup --ignore-not-found",
	applyAllButExpenses,
	"rollout status statefulset/postgres --timeout=7s",
	"wait --for=condition=complete job/db-bootstrap --timeout=7s",
	"wait --for=condition=complete job/expenses-migrate --timeout=7s",
	waitAuditMigrate,
	waitAuditRollout,
	applyEverything,
	"rollout status deployment/expenses --timeout=7s",
}

// runApplyRelease sources scripts/lib.sh in bash and calls apply_release with
// a stub kubectl that records its arguments and fails on the call failOn. It
// returns the recorded calls and the exit code of the helper.
func runApplyRelease(t *testing.T, script, failOn string) ([]string, int) {
	t.Helper()
	dir := t.TempDir()
	stub := `#!/bin/sh
printf '%s\n' "$*" >>"$STUB_LOG"
[ "$*" != "$STUB_FAIL_ON" ]
`
	// #nosec G306 -- the stub has to be executable.
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(dir, "calls.log")
	if failOn != "" {
		failOn = kubectlPrefix + failOn
	}
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = "../.."
	cmd.Env = append(os.Environ(),
		"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"KUBE_CONTEXT=", "CTX=stub-context", "NS=expense-platform-local",
		"STUB_LOG="+logFile, "STUB_FAIL_ON="+failOn)
	out, err := cmd.CombinedOutput()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("bash: %v\n%s", err, out)
	}
	b, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("kubectl was not called: %v\n%s", err, out)
	}
	var calls []string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		call, ok := strings.CutPrefix(line, kubectlPrefix)
		if !ok {
			t.Errorf("kubectl call without the stand's context and namespace: %q", line)
		}
		calls = append(calls, call)
	}
	return calls, code
}

// The two ways a caller can run the helper. In a condition bash suspends
// "set -e" inside the function, so the helper must stop by itself.
var releaseCallers = map[string]string{
	"errexit":   `set -euo pipefail; source scripts/lib.sh; apply_release GEN 7s`,
	"condition": `set -euo pipefail; source scripts/lib.sh; if apply_release GEN 7s; then exit 0; else exit 9; fi`,
}

func TestApplyReleaseOrder(t *testing.T) {
	for name, script := range releaseCallers {
		t.Run(name, func(t *testing.T) {
			calls, code := runApplyRelease(t, script, "")
			if code != 0 {
				t.Errorf("exit code = %d, want 0", code)
			}
			if !slices.Equal(calls, releaseOrder) {
				t.Errorf("kubectl calls:\n  %s\nwant:\n  %s", strings.Join(calls, "\n  "), strings.Join(releaseOrder, "\n  "))
			}
		})
	}
}

// TestApplyReleaseStopsOnFailure: whatever fails before the second apply, the
// helper fails and the new expenses build is never applied.
func TestApplyReleaseStopsOnFailure(t *testing.T) {
	last := slices.Index(releaseOrder, applyEverything)
	for _, required := range []string{applyAllButExpenses, waitAuditMigrate, waitAuditRollout} {
		if i := slices.Index(releaseOrder, required); i < 0 || i >= last {
			t.Fatalf("%q is not a step before the second apply", required)
		}
	}
	for caller, script := range releaseCallers {
		for i, failing := range releaseOrder[:last] {
			t.Run(caller+"/"+failing, func(t *testing.T) {
				calls, code := runApplyRelease(t, script, failing)
				if code == 0 {
					t.Error("the helper succeeded although a step failed")
				}
				if !slices.Equal(calls, releaseOrder[:i+1]) {
					t.Errorf("kubectl calls after the failure:\n  %s\nwant the helper to stop at the failed step", strings.Join(calls, "\n  "))
				}
			})
		}
		// A failed expenses rollout is reported too.
		t.Run(caller+"/expenses rollout", func(t *testing.T) {
			if _, code := runApplyRelease(t, script, releaseOrder[len(releaseOrder)-1]); code == 0 {
				t.Error("the helper succeeded although the expenses rollout failed")
			}
		})
	}
}

// TestExpensesLabelSelectsOnlyTheService: the first apply leaves out exactly
// the expenses Deployment and Service. Anything else with that label, for
// example a migration job, would be missing while audit rolls out.
func TestExpensesLabelSelectsOnlyTheService(t *testing.T) {
	for _, overlay := range overlays {
		t.Run(overlay, func(t *testing.T) {
			var got []string
			for _, o := range render(t, overlay) {
				if o.str("metadata", "labels", "app.kubernetes.io/name") == "expenses" {
					got = append(got, o.id())
				}
			}
			slices.Sort(got)
			if want := []string{"Deployment/expenses", "Service/expenses"}; !slices.Equal(got, want) {
				t.Errorf("objects labelled app.kubernetes.io/name=expenses = %v, want %v", got, want)
			}
		})
	}
}

// TestDeployScriptsReleaseThroughHelper: neither script applies the generated
// kustomization by itself.
func TestDeployScriptsReleaseThroughHelper(t *testing.T) {
	for _, script := range []string{"scripts/deploy-local.sh", "scripts/aws/deploy.sh"} {
		t.Run(script, func(t *testing.T) {
			path := filepath.Join("../..", script)
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			helper := 0
			for _, line := range strings.Split(string(b), "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, `apply_release "$gen" `) {
					helper++
				}
				if strings.Contains(line, "apply") && strings.Contains(line, "$gen") && !strings.HasPrefix(line, "apply_release ") {
					t.Errorf("applies the generated kustomization outside apply_release: %s", line)
				}
			}
			if helper != 1 {
				t.Errorf("%d calls of apply_release, want 1", helper)
			}
			if out, err := exec.Command("bash", "-n", path).CombinedOutput(); err != nil {
				t.Errorf("bash -n: %v\n%s", err, out)
			}
		})
	}
}

# Shared helpers for the deploy scripts. Source, do not execute.

# Every kubectl call passes --context and -n explicitly, so the current
# context of the shell does not matter. Refuse unknown contexts and any
# namespace other than the stand's own (never touch other workloads).
guard_target() {
  local ctx="${KUBE_CONTEXT:-$1}" ns="$2"
  if ! kubectl config get-contexts -o name | grep -qx "$ctx"; then
    echo "refusing: kube context '$ctx' does not exist" >&2
    exit 1
  fi
  case "$ns" in
    expense-platform-local|expense-platform) ;;
    *) echo "refusing: unexpected namespace '$ns'" >&2; exit 1 ;;
  esac
  echo "target: context=$ctx namespace=$ns"
}

k() { kubectl --context "${KUBE_CONTEXT:-$CTX}" -n "$NS" "$@"; }

step() { printf '\n\033[1m== %s\033[0m\n' "$*"; }

# apply_release <generated kustomization> <timeout per wait, e.g. 180s>
#
# Releases audit before expenses. An audit build that does not know an event
# type refuses it for good and the outbox parks the event, so the expenses
# build that may emit a new type is applied only after audit's migration and
# rollout are complete. Every step returns on failure, also where the caller
# suspends "set -e": the previous expenses build then keeps serving.
apply_release() {
  local gen="$1" timeout="$2" job

  step "Apply everything except expenses"
  # Jobs are immutable; delete finished setup jobs so they run again.
  k delete job -l expense-platform/job=setup --ignore-not-found >/dev/null || return
  # The label value names only the expenses Deployment and Service
  # (tests/manifests/deploy_order_test.go); both migration jobs are included.
  k apply -k "$gen" -l 'app.kubernetes.io/name!=expenses' || return

  step "Wait for database setup and audit"
  k rollout status statefulset/postgres --timeout="$timeout" || return
  for job in db-bootstrap expenses-migrate audit-migrate; do
    k wait --for=condition=complete "job/$job" --timeout="$timeout" || return
  done
  k rollout status deployment/audit --timeout="$timeout" || return

  step "Apply expenses"
  k apply -k "$gen" || return
  k rollout status deployment/expenses --timeout="$timeout" || return
}

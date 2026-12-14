#!/usr/bin/env bash
# Checks when run_e2e_tests.sh passes and fails, with real pytest on generated
# suites. Needs no cluster.
#
# Usage: ./test_run_e2e_tests.sh
#   PYTHON  interpreter with test/e2e/requirements-lock.txt installed (default: python3)

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PYTHON="$(command -v "${PYTHON:-python3}")"
"$PYTHON" -c 'import pytest, pytest_html, xdist'

workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT

# The runner derives its suite, venv and reports from the path it is started by.
e2e="$workdir/test/e2e"
bin="$e2e/.venv/bin"
log="$workdir/run.log"
mkdir -p "$e2e/tests" "$bin"
ln -s "$SCRIPT_DIR" "$e2e/scripts"
ln -s "$SCRIPT_DIR/../pyproject.toml" "$e2e/pyproject.toml"
ln -s "$SCRIPT_DIR/../tests" "$e2e/real-tests"
touch "$e2e/requirements.txt" "$bin/activate"

# shellcheck disable=SC2016  # the stub expands them
printf '#!/bin/sh\n[ "$1 $2" = "-m pip" ] || exec "%s" "$@"\n' "$PYTHON" >"$bin/python"
printf '#!/bin/sh\nexec "%s" -m pytest "$@"\n' "$PYTHON" >"$bin/pytest"
printf '#!/bin/sh\nexit 1\n' | tee "$bin/oc" >"$bin/kubectl"
chmod +x "$bin"/*

# write_suite <marker>[,<marker>]:<pass|skip|fail>...
write_suite() {
    local spec marker n=0
    echo "import pytest"
    echo "pytestmark = pytest.mark.xdist_group('suite')  # the real conftest.py requires one"
    for spec in "$@"; do
        n=$((n + 1))
        marker="${spec%:*}"
        for marker in ${marker//,/ }; do
            echo "@pytest.mark.${marker}"
        done
        echo "def test_${n}():"
        case "${spec#*:}" in
            pass) echo "    pass" ;;
            skip) echo "    pytest.skip('not on this cluster')" ;;
            fail) echo "    pytest.fail('broken')" ;;
            *) echo "unknown outcome in '$spec'" >&2; return 1 ;;
        esac
    done
}

failures=0

# check <name> <exit code> <expected output> <suite> [VAR=value | runner argument]...
check() {
    local name="$1" want_rc="$2" want_output="$3" suite="$4" rc=0 arg
    local vars=() args=()
    shift 4
    for arg in "$@"; do
        if [[ "$arg" =~ ^[A-Z0-9_]+= ]]; then vars+=("$arg"); else args+=("$arg"); fi
    done

    rm -rf "$e2e/reports"
    # shellcheck disable=SC2086  # a suite is a list of words
    write_suite $suite >"$e2e/tests/test_suite.py"
    env -i PATH="$bin:$PATH" KUBECONFIG=/dev/null E2E_PYTHON="$PYTHON" PYTHONDONTWRITEBYTECODE=1 \
        DEPLOYMENT_NAMESPACE=none E2E_PARALLEL_WORKERS=1 ${vars[@]+"${vars[@]}"} \
        "$e2e/scripts/run_e2e_tests.sh" ${args[@]+"${args[@]}"} >"$log" 2>&1 || rc=$?

    if [[ "$rc" -eq "$want_rc" ]] && grep -qF -- "$want_output" "$log"; then
        echo "ok   - $name"
        return
    fi
    echo "FAIL - $name: exit $rc, want $want_rc and output '$want_output'"
    tail -n 15 "$log" | sed 's/^/       /'
    failures=$((failures + 1))
}

completed="E2E tests completed"
all_skipped="no test ran against the cluster"

check "all tests skipped" 1 "$all_skipped" "full_suite:skip serial:skip"
check "all tests skipped under xdist" 1 "$all_skipped" "full_suite:skip" E2E_PARALLEL_WORKERS=2
# The real tests, so that renaming one without updating SUITE_CHECKS in the runner fails here.
check "only checks of the suite itself passed" 1 "$all_skipped" "full_suite:skip serial:skip" \
    GATEWAY_HOST=localhost E2E_PARALLEL_WORKERS=2 -- tests "$e2e/real-tests/test_xdist_config.py" \
    "$e2e/real-tests/test_trlp_rate_grouping.py::TestExpectedShapeHelpers"
# Wait-mode tests use a fake cluster and run in the smoke subset.
write_suite smoke:pass >"$e2e/test_wait_mode.py"
check "only offline wait-mode tests passed" 1 "$all_skipped" "smoke:skip" \
    --smoke-only -- tests test_wait_mode.py
check "skipped and passed in one pass" 0 "$completed" "full_suite:skip full_suite:pass"
check "one pass all skipped, another ran" 0 "$completed" "full_suite:skip serial:pass"
check "optional passes empty" 0 "$completed" "full_suite:pass"
check "optional passes empty under xdist" 0 "$completed" "full_suite:pass" E2E_PARALLEL_WORKERS=2

check "required pass 1 empty" 1 "pass 1 (non-serial) must not be empty" "serial:pass"
check "required pass 1 empty under xdist" 1 "pass 1 (non-serial) must not be empty" "serial:pass" \
    E2E_PARALLEL_WORKERS=2
check "required pass 1 empty by selection" 0 "$completed" "serial:pass full_suite:pass" -- -k test_1
check "required nightly pass empty" 1 "pass 3 (nightly) must not be empty" "full_suite:pass" \
    MAAS_PYTEST_INCLUDE_NIGHTLY=true
check "required nightly parallel pass empty" 1 "pass 3 (nightly parallel) must not be empty" \
    "full_suite:pass nightly,serial:pass" MAAS_PYTEST_INCLUDE_NIGHTLY=true E2E_NIGHTLY_WORKERS=2
check "nightly serial pass empty" 0 "$completed" "full_suite:pass nightly:pass" \
    MAAS_PYTEST_INCLUDE_NIGHTLY=true E2E_NIGHTLY_WORKERS=2
check "required limitador triage pass empty" 1 "limitador triage must not be empty" "serial:pass" \
    --limitador-triage

check "report path forwarded by the caller" 0 "$completed" "full_suite:pass" -- --junit-xml "$workdir/own.xml"
# shellcheck disable=SC2016  # pytest expands both variables in the pass environment
check "report path with environment variables" 0 "$completed" "full_suite:pass" \
    REPORT_ROOT="$workdir" -- '--junitxml=$REPORT_ROOT/$E2E_PYTEST_PASS.xml'

echo "--junitxml=$workdir/redirected.xml" >"$workdir/pytest.args"
check "report path from a pytest argument file" 0 "$completed" "full_suite:pass" -- "@$workdir/pytest.args"
# A redirected rerun leaves the first run's successful default report in place.
check "first run in shared artifacts directory" 0 "$completed" "full_suite:pass" ARTIFACTS_DIR="$workdir/shared"
check "redirected rerun ignores stale success" 1 "$all_skipped" "full_suite:skip" \
    ARTIFACTS_DIR="$workdir/shared" -- "@$workdir/pytest.args"
check "invalid report fails the pass" 1 "cannot read JUnit report" "full_suite:pass" -- --junitxml=/dev/null

check "failed pass next to a skipped one" 1 "failed (parallel_rc=0, serial_rc=1, nightly_rc=0)" \
    "full_suite:skip serial:fail"

if [[ "$failures" -gt 0 ]]; then
    echo "$failures check(s) failed"
    exit 1
fi

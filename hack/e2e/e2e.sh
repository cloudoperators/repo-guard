#!/usr/bin/env bash
set -euo pipefail

# End-to-end helper for local k3d-based testing of repo-guard Helm chart
# Commands:
#   up        - create k3d cluster
#   down      - delete k3d cluster
#   install   - generate values from test.env, install CRDs and Helm chart
#   test      - run basic runtime checks against running cluster
#
# Options (env):
#   K3D_CLUSTER    - cluster name (default: repo-guard)
#   NAMESPACE      - namespace (default: default)
#   HELM_RELEASE   - release name (default: repo-guard)
#   CHART_PATH     - path to chart (default: charts/repo-guard)
#   CONTAINER_TOOL - docker or podman (default: docker)
#   E2E_IMAGE_REPO - local image repo name to build/use (default: repo-guard)
#   E2E_IMAGE_TAG  - local image tag to build/use  (default: e2e)
#   E2E_IMAGE      - full image reference (overrides repo+tag)
#   E2E_SKIP_BUILD - if "true", do not build image during `up`
#   E2E_SKIP_IMPORT- if "true", do not import image into k3d during `up`

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" &>/dev/null && pwd)
ROOT_DIR=$(cd -- "${SCRIPT_DIR}/../.." &>/dev/null && pwd)

K3D_CLUSTER=${K3D_CLUSTER:-repo-guard}
NAMESPACE=${NAMESPACE:-default}
SECONDARY_NAMESPACE=${SECONDARY_NAMESPACE:-repo-guard-e2e-2}
HELM_RELEASE=${HELM_RELEASE:-repo-guard}
CHART_PATH=${CHART_PATH:-${ROOT_DIR}/charts/repo-guard}
VALUES_OUT=${VALUES_OUT:-${SCRIPT_DIR}/values.generated.yaml}
ENV_FILE_DEFAULT=${ENV_FILE_DEFAULT:-${ROOT_DIR}/internal/controller/test.env}
CONTAINER_TOOL=${CONTAINER_TOOL:-docker}
E2E_IMAGE_REPO=${E2E_IMAGE_REPO:-repo-guard}
E2E_IMAGE_TAG=${E2E_IMAGE_TAG:-e2e}
E2E_IMAGE=${E2E_IMAGE:-${E2E_IMAGE_REPO}:${E2E_IMAGE_TAG}}
E2E_TRIGGER_LABEL_KEY=${E2E_TRIGGER_LABEL_KEY:-repo-guard.cloudoperators.dev/trigger}
# Default to using the in-repo dummy EMP HTTP server for E2E runs.
# Set USE_DUMMY_EMP_HTTP=false to use external Profiles instead.
USE_DUMMY_EMP_HTTP=${USE_DUMMY_EMP_HTTP:-true}

# Default to using a local dummy LDAP server too.
# Set USE_DUMMY_LDAP=false to use external LDAP defined in test.env
USE_DUMMY_LDAP=${USE_DUMMY_LDAP:-true}

# Run dummy servers inside the k3d cluster instead of on localhost (recommended)
# When true, this script will build small images for the dummy servers, import
# them into the k3d cluster, deploy them as Deployments+Services, and point Helm
# values at their in-cluster DNS addresses.
USE_INCLUSTER_DUMMIES=${USE_INCLUSTER_DUMMIES:-true}

DUMMY_EMP_HTTP_PID=""
DUMMY_EMP_HTTP_READY_FILE=""
DUMMY_EMP_HTTP_BASE=""

DUMMY_LDAP_PID=""
DUMMY_LDAP_READY_FILE=""
DUMMY_LDAP_BASE=""

# Default image names for in-cluster dummies (can be overridden by env)
EMP_DUMMY_IMAGE=${EMP_DUMMY_IMAGE:-repo-guard-emp-http-dummy:e2e}
LDAP_DUMMY_IMAGE=${LDAP_DUMMY_IMAGE:-repo-guard-ldap-dummy:e2e}

# Use in-cluster mock GitHub API server instead of real GitHub.
# When true (the default), a lightweight mock server is deployed inside the
# k3d cluster and all GitHub API calls from the controller are served by it.
# Set USE_MOCK_GITHUB=false to run against real GitHub (nightly/live mode).
USE_MOCK_GITHUB=${USE_MOCK_GITHUB:-true}

MOCK_GITHUB_IMAGE=${MOCK_GITHUB_IMAGE:-repo-guard-github-mock:e2e}
MOCK_GITHUB_BASE=""

# --- Minimal logging helpers (early) ---
# Some functions below use these before their full definitions appear later.
# Define lightweight versions if they are not already defined; later, richer
# definitions (if present) can override these.
if ! declare -f ts >/dev/null 2>&1; then
  ts() { date '+%Y-%m-%d %H:%M:%S'; }
fi
if ! declare -f log_info >/dev/null 2>&1; then
  log_info() { echo "[$(ts)] INFO: $*" >&2; }
fi
if ! declare -f log_warn >/dev/null 2>&1; then
  log_warn() { echo "[$(ts)] WARN: $*" >&2; }
fi
if ! declare -f log_error >/dev/null 2>&1; then
  log_error() { echo "[$(ts)] ERROR: $*" >&2; }
fi
if ! declare -f log_step >/dev/null 2>&1; then
  log_step() { echo "[$(ts)] >>> $*" >&2; }
fi

require() {
  command -v "$1" >/dev/null 2>&1 || { echo "ERROR: $1 is required." >&2; exit 1; }
}

check_prereqs() {
  require k3d
  require kubectl
  require helm
  require awk
  require sed
  require ${CONTAINER_TOOL}
  # Local dummy servers need 'go' only when not using in-cluster dummies
  if [[ "${USE_INCLUSTER_DUMMIES}" != "true" ]]; then
    if [[ "${USE_DUMMY_EMP_HTTP}" == "true" ]]; then
      require go
    fi
    if [[ "${USE_DUMMY_LDAP}" == "true" ]]; then
      require go
    fi
  fi
}

# Ensure we are targeting the expected k3d cluster context for tests,
# otherwise ask the user for confirmation before proceeding.
ensure_test_context_or_confirm() {
  local expected_ctx="k3d-${K3D_CLUSTER}"
  local current_ctx
  current_ctx=$(kubectl config current-context 2>/dev/null || true)

  # If kubectl has no current-context, this is suspicious.
  if [[ -z "${current_ctx}" ]]; then
    echo "[$(ts)] WARN: kubectl has no current-context configured." >&2
  fi

  # If current context already matches the expected k3d context, continue silently.
  if [[ "${current_ctx}" == "${expected_ctx}" ]]; then
    return 0
  fi

  # Best-effort: detect if the expected context exists to provide a helpful hint.
  local has_expected="false"
  if kubectl config get-contexts -o name 2>/dev/null | grep -qx "${expected_ctx}"; then
    has_expected="true"
  fi

  echo "[$(ts)] ATTENTION: E2E tests are about to run against kubectl context: '${current_ctx:-<none>}'" >&2
  echo "[$(ts)] Expected k3d context for this run: '${expected_ctx}'" >&2
  if [[ "${has_expected}" == "true" ]]; then
    echo "[$(ts)] HINT: Switch with 'kubectl config use-context ${expected_ctx}' or run 'make e2e-up' to (re)create and export kubeconfig." >&2
  else
    echo "[$(ts)] HINT: Run 'make e2e-up' to create the k3d cluster and export kubeconfig for this script." >&2
  fi

  # Ask for confirmation only if interactive; otherwise, fail safe.
  if [[ -t 0 ]]; then
    read -r -p "Proceed with NON-k3d context '${current_ctx:-<none>}'? [y/N]: " reply
    case "${reply}" in
      y|Y|yes|YES)
        echo "[$(ts)] Proceeding as requested..." >&2
        return 0
        ;;
      *)
        echo "[$(ts)] Aborting per user choice. Please switch to '${expected_ctx}' and re-run." >&2
        exit 1
        ;;
    esac
  else
    echo "[$(ts)] Non-interactive session detected; aborting to avoid running tests against the wrong cluster." >&2
    echo "[$(ts)] Please switch to '${expected_ctx}' (kubectl config use-context ${expected_ctx}) and re-run." >&2
    exit 1
  fi
}

# Ensure kubeconfig exists on disk and export KUBECONFIG for this session
ensure_kubeconfig_env() {
  local kube_file="${SCRIPT_DIR}/.kubeconfig_${K3D_CLUSTER}"
  log_step "Exporting kubeconfig for cluster ${K3D_CLUSTER}"

  # If cluster doesn't exist, we can't get kubeconfig.
  # For commands like github-cleanup, this shouldn't be fatal.
  if ! k3d cluster list "${K3D_CLUSTER}" >/dev/null 2>&1; then
    log_warn "Cluster ${K3D_CLUSTER} not found; skipping kubeconfig export."
    return 0
  fi

  # Write kubeconfig content to a stable path for the session
  if ! k3d kubeconfig get "${K3D_CLUSTER}" > "${kube_file}" 2>/dev/null; then
    log_warn "Failed to get kubeconfig for cluster ${K3D_CLUSTER}; skipping export."
    return 0
  fi
  export KUBECONFIG="${kube_file}"
  log_info "KUBECONFIG=${KUBECONFIG}"
}

# Build manager image locally using the selected container tool
build_image() {
  log_step "Building local image: ${E2E_IMAGE}"
  (cd "${ROOT_DIR}" && ${CONTAINER_TOOL} build -t "${E2E_IMAGE}" .)
}

# Import a local image into the k3d cluster so Kubernetes can pull it without a registry
import_image() {
  log_step "Importing image into k3d cluster ${K3D_CLUSTER}: ${E2E_IMAGE}"
  k3d image import -c "${K3D_CLUSTER}" "${E2E_IMAGE}" --mode direct
}

# Helper to read VAR=value from test.env with optional quotes
read_env_var() {
  local name=$1
  local file=${2:-$ENV_FILE_DEFAULT}
  local val
  # support optional spaces around '=' in env file (e.g., VAR = "value")
  # Use [[:space:]] to be robust against tabs etc.
  val=$(grep -E "^${name}[[:space:]]*=" "$file" | tail -n1 | sed -E 's/^[^=]+=//') || true
  # remove surrounding quotes (single or double) and trim spaces
  val=$(echo -n "$val" | sed -E "s/^[[:space:]]*[\"']?//; s/[\"']?[[:space:]]*$//")
  echo -n "$val"
}

cmd_up() {
  section_begin "k3d cluster UP (${K3D_CLUSTER})"
  check_prereqs
  if k3d cluster list | awk 'NR>1 {print $1}' | grep -qx "${K3D_CLUSTER}"; then
    log_info "k3d cluster ${K3D_CLUSTER} already exists"
    # Ensure kubeconfig is written and exported for subsequent kubectl/helm commands
    ensure_kubeconfig_env
    # Optionally build and import image into existing cluster
    if [[ "${E2E_SKIP_BUILD:-false}" != "true" ]]; then
      build_image
    else
      log_info "E2E_SKIP_BUILD=true → skipping image build"
    fi
    if [[ "${E2E_SKIP_IMPORT:-false}" != "true" ]]; then
      import_image
    else
      log_info "E2E_SKIP_IMPORT=true → skipping k3d image import"
    fi
    section_end
    return 0
  fi
  log_step "Creating k3d cluster: ${K3D_CLUSTER}"
  k3d cluster create "${K3D_CLUSTER}" --wait --timeout 120s
  # Write kubeconfig and export KUBECONFIG for this session
  ensure_kubeconfig_env
  # Build and import local image for immediate use
  if [[ "${E2E_SKIP_BUILD:-false}" != "true" ]]; then
    build_image
  else
    log_info "E2E_SKIP_BUILD=true → skipping image build"
  fi
  if [[ "${E2E_SKIP_IMPORT:-false}" != "true" ]]; then
    import_image
  else
    log_info "E2E_SKIP_IMPORT=true → skipping k3d image import"
  fi
  section_end
}

cmd_down() {
  check_prereqs
  section_begin "k3d cluster DOWN (${K3D_CLUSTER})"
  log_step "Deleting k3d cluster: ${K3D_CLUSTER}"
  k3d cluster delete "${K3D_CLUSTER}" || true
  # Best-effort cleanup of kubeconfig file for this cluster
  local kube_file="${SCRIPT_DIR}/.kubeconfig_${K3D_CLUSTER}"
  if [[ -f "${kube_file}" ]]; then
    rm -f "${kube_file}" || true
  fi
  section_end
}

cmd_gen_values() {
  log_step "Generating Helm values from internal/controller/test.env -> ${VALUES_OUT}"
  local -a extra_env=()
  if [[ -n "${DUMMY_EMP_HTTP_BASE}" ]]; then
    extra_env+=(EMP_HTTP_DUMMY_BASE="${DUMMY_EMP_HTTP_BASE}")
    # Ensure any existing EMP_HTTP_ENDPOINT in the environment does not override our dummy base
    extra_env+=(EMP_HTTP_ENDPOINT="")
    extra_env+=(EMP_HTTP_TEST_CONNECTION_URL="")
  fi
  if [[ -n "${DUMMY_LDAP_BASE}" ]]; then
    extra_env+=(LDAP_HOST_OVERRIDE="${DUMMY_LDAP_BASE}")
  fi
  if [[ -n "${MOCK_GITHUB_BASE}" ]]; then
    extra_env+=(MOCK_GITHUB_V3_API_URL="${MOCK_GITHUB_BASE}/api/v3/")
  fi
  # With 'set -u' enabled, expanding an empty array triggers an error. Avoid that.
  if ((${#extra_env[@]})); then
    ( env "${extra_env[@]}" bash "${SCRIPT_DIR}/gen-values.sh" "${ROOT_DIR}/internal/controller/test.env" >"${VALUES_OUT}" )
  else
    ( bash "${SCRIPT_DIR}/gen-values.sh" "${ROOT_DIR}/internal/controller/test.env" >"${VALUES_OUT}" )
  fi
  log_info "Generated values file at ${VALUES_OUT}"
}

# Build and import dummy EMP HTTP server image into k3d
build_import_dummy_emp_image() {
  local img="${EMP_DUMMY_IMAGE}"
  log_step "Building dummy EMP HTTP image: ${img}"
  local tmpdir
  tmpdir=$(mktemp -d)
  cat >"${tmpdir}/Dockerfile" <<'EOF'
FROM --platform=$BUILDPLATFORM golang:1.27 as build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -o /out/emp-http-server ./hack/emp-http-server

FROM gcr.io/distroless/base-debian12:nonroot
WORKDIR /app
COPY --from=build /out/emp-http-server /app/emp-http-server
EXPOSE 18080
USER nonroot
ENTRYPOINT ["/app/emp-http-server"]
EOF
  (${CONTAINER_TOOL} build -f "${tmpdir}/Dockerfile" -t "${img}" "${ROOT_DIR}" >/dev/null)
  rm -rf "${tmpdir}"
  log_step "Importing image into k3d: ${img}"
  k3d image import --cluster "${K3D_CLUSTER}" "${img}" --mode direct >/dev/null
}

# Build and import dummy LDAP server image into k3d
build_import_dummy_ldap_image() {
  local img="${LDAP_DUMMY_IMAGE}"
  log_step "Building dummy LDAP image: ${img}"
  local tmpdir
  tmpdir=$(mktemp -d)
  cat >"${tmpdir}/Dockerfile" <<'EOF'
FROM --platform=$BUILDPLATFORM golang:1.27 as build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -o /out/ldap-testserver ./hack/ldap-testserver

FROM gcr.io/distroless/base-debian12:nonroot
WORKDIR /app
COPY --from=build /out/ldap-testserver /app/ldap-testserver
EXPOSE 1389
USER nonroot
ENTRYPOINT ["/app/ldap-testserver"]
EOF
  (${CONTAINER_TOOL} build -f "${tmpdir}/Dockerfile" -t "${img}" "${ROOT_DIR}" >/dev/null)
  rm -rf "${tmpdir}"
  log_step "Importing image into k3d: ${img}"
  k3d image import --cluster "${K3D_CLUSTER}" "${img}" --mode direct >/dev/null
}

# Deploy in-cluster EMP HTTP dummy as Deployment+Service
deploy_incluster_emp_http() {
  local du dp gid uid
  du=$(read_env_var EMP_HTTP_USERNAME)
  dp=$(read_env_var EMP_HTTP_PASSWORD)
  gid=$(read_env_var EMP_HTTP_GROUP_ID)
  uid=$(read_env_var EMP_HTTP_USER_INTERNAL_USERNAME)

  log_step "Deploying in-cluster EMP HTTP dummy (namespace ${NAMESPACE})"
  cat <<EOF | kubectl apply -n "${NAMESPACE}" -f - >/dev/null
apiVersion: apps/v1
kind: Deployment
metadata:
  name: emp-http
spec:
  replicas: 1
  selector:
    matchLabels: {app: emp-http}
  template:
    metadata:
      labels: {app: emp-http}
    spec:
      containers:
        - name: emp-http
          image: ${EMP_DUMMY_IMAGE}
          args: ["-listen", ":18080"]
          ports:
            - name: http
              containerPort: 18080
          env:
            - name: EMP_HTTP_USERNAME
              value: "${du}"
            - name: EMP_HTTP_PASSWORD
              value: "${dp}"
            - name: EMP_HTTP_CLIENT_ID
              value: "dummy-client-id"
            - name: EMP_HTTP_CLIENT_SECRET
              value: "dummy-client-secret"
            - name: EMP_HTTP_GROUP_ID
              value: "${gid}"
            - name: EMP_HTTP_USER_INTERNAL_USERNAME
              value: "${uid}"
---
apiVersion: v1
kind: Service
metadata:
  name: emp-http
spec:
  selector:
    app: emp-http
  ports:
    - name: http
      port: 18080
      targetPort: 18080
      protocol: TCP
EOF
  kubectl -n "${NAMESPACE}" rollout status deploy/emp-http --timeout=2m >/dev/null
}

# Deploy in-cluster LDAP dummy as Deployment+Service
deploy_incluster_ldap() {
  local bindDN bindPW baseDN group user
  bindDN=$(read_env_var LDAP_GROUP_PROVIDER_BIND_DN)
  bindPW=$(read_env_var LDAP_GROUP_PROVIDER_BIND_PW)
  baseDN=$(read_env_var LDAP_GROUP_PROVIDER_BASE_DN)
  group=$(read_env_var LDAP_GROUP_PROVIDER_GROUP_NAME)
  user=$(read_env_var LDAP_GROUP_PROVIDER_USER_INTERNAL_USERNAME)

  log_step "Deploying in-cluster LDAP dummy (namespace ${NAMESPACE})"
  cat <<EOF | kubectl apply -n "${NAMESPACE}" -f - >/dev/null
apiVersion: apps/v1
kind: Deployment
metadata:
  name: ldap-dummy
spec:
  replicas: 1
  selector:
    matchLabels: {app: ldap-dummy}
  template:
    metadata:
      labels: {app: ldap-dummy}
    spec:
      containers:
        - name: ldap
          image: ${LDAP_DUMMY_IMAGE}
          args: ["-listen", ":1389"]
          ports:
            - name: ldap
              containerPort: 1389
          env:
            - name: LDAP_GROUP_PROVIDER_BIND_DN
              value: "${bindDN}"
            - name: LDAP_GROUP_PROVIDER_BIND_PW
              value: "${bindPW}"
            - name: LDAP_GROUP_PROVIDER_BASE_DN
              value: "${baseDN}"
            - name: LDAP_GROUP_PROVIDER_GROUP_NAME
              value: "${group}"
            - name: LDAP_GROUP_PROVIDER_USER_INTERNAL_USERNAME
              value: "${user}"
---
apiVersion: v1
kind: Service
metadata:
  name: ldap-dummy
spec:
  selector:
    app: ldap-dummy
  ports:
    - name: ldap
      port: 1389
      targetPort: 1389
      protocol: TCP
EOF
  kubectl -n "${NAMESPACE}" rollout status deploy/ldap-dummy --timeout=2m >/dev/null
}

# Build and import mock GitHub API server image into k3d
build_import_mock_github_image() {
  local img="${MOCK_GITHUB_IMAGE}"
  log_step "Building mock GitHub API server image: ${img}"
  local tmpdir
  tmpdir=$(mktemp -d)
  cat >"${tmpdir}/Dockerfile" <<'EOF'
FROM --platform=$BUILDPLATFORM golang:1.27 as build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -o /out/github-mock-server ./hack/github-mock-server

FROM gcr.io/distroless/base-debian12:nonroot
WORKDIR /app
COPY --from=build /out/github-mock-server /app/github-mock-server
EXPOSE 8080
USER nonroot
ENTRYPOINT ["/app/github-mock-server"]
EOF
  (${CONTAINER_TOOL} build -f "${tmpdir}/Dockerfile" -t "${img}" "${ROOT_DIR}" >/dev/null)
  rm -rf "${tmpdir}"
  log_step "Importing image into k3d: ${img}"
  k3d image import --cluster "${K3D_CLUSTER}" "${img}" --mode direct >/dev/null
}

# Deploy in-cluster mock GitHub API server as Deployment+Service.
# Reads org/user/team info from test.env to configure the mock's canned data.
deploy_incluster_mock_github() {
  local org members owners teams repos
  org=$(read_env_var ORGANIZATION)

  # Build MOCK_GITHUB_MEMBERS: "login:id" pairs from test.env
  local u0_login u0_id u1_login u1_id u2_login u2_id ldap_login ldap_id
  u0_login=$(read_env_var USER_0_GITHUB_USERNAME)
  u0_id=$(read_env_var USER_0_GITHUB_USERID)
  u1_login=$(read_env_var USER_1_GITHUB_USERNAME)
  u1_id=$(read_env_var USER_1_GITHUB_USERID)
  u2_login=$(read_env_var USER_2_GITHUB_USERNAME)
  u2_id=$(read_env_var USER_2_GITHUB_USERID)
  ldap_login=$(read_env_var LDAP_GROUP_PROVIDER_USER_GITHUB_USERNAME)
  ldap_id=$(read_env_var LDAP_GROUP_PROVIDER_USER_GITHUB_USERID)
  members="${u0_login}:${u0_id},${u1_login}:${u1_id},${u2_login}:${u2_id},${ldap_login}:${ldap_id}"
  owners="${u0_login}:${u0_id}"

  # Build MOCK_GITHUB_TEAMS: "slug:id" pairs
  local t1 t2 owner_team ldap_team emp_team static_team
  t1=$(read_env_var TEAM_1)
  t2=$(read_env_var TEAM_2)
  owner_team=$(read_env_var ORGANIZATION_OWNER_TEAM)
  ldap_team=$(read_env_var LDAP_GROUP_PROVIDER_TEAM_NAME)
  emp_team=$(read_env_var EMP_HTTP_TEAM_NAME)
  static_team=$(read_env_var EMP_STATIC_TEAM_NAME)
  teams="${t1}:1,${t2}:2,${owner_team}:3,${ldap_team}:4,${emp_team}:5,${static_team}:6"

  # Repos: two canned repos for the repository scenario tests
  repos="e2e-pub:public,e2e-priv:private"

  log_step "Deploying in-cluster mock GitHub API server (namespace ${NAMESPACE})"
  cat <<EOF | kubectl apply -n "${NAMESPACE}" -f - >/dev/null
apiVersion: apps/v1
kind: Deployment
metadata:
  name: github-mock
spec:
  replicas: 1
  selector:
    matchLabels: {app: github-mock}
  template:
    metadata:
      labels: {app: github-mock}
    spec:
      containers:
        - name: github-mock
          image: ${MOCK_GITHUB_IMAGE}
          args: ["-listen", ":8080"]
          ports:
            - name: http
              containerPort: 8080
          env:
            - name: MOCK_GITHUB_ORG
              value: "${org}"
            - name: MOCK_GITHUB_MEMBERS
              value: "${members}"
            - name: MOCK_GITHUB_OWNERS
              value: "${owners}"
            - name: MOCK_GITHUB_TEAMS
              value: "${teams}"
            - name: MOCK_GITHUB_REPOS
              value: "${repos}"
---
apiVersion: v1
kind: Service
metadata:
  name: github-mock
spec:
  selector:
    app: github-mock
  ports:
    - name: http
      port: 8080
      targetPort: 8080
      protocol: TCP
EOF
  kubectl -n "${NAMESPACE}" rollout status deploy/github-mock --timeout=2m >/dev/null
}

start_dummy_emp_http() {
  if [[ "${USE_DUMMY_EMP_HTTP}" != "true" ]]; then
    return 0
  fi
  # If using in-cluster dummies, do not start local server
  if [[ "${USE_INCLUSTER_DUMMIES}" == "true" ]]; then
    return 0
  fi
  if [[ -n "${DUMMY_EMP_HTTP_PID}" ]]; then
    return 0
  fi
  log_step "Starting dummy Generic HTTP provider server"
  DUMMY_EMP_HTTP_READY_FILE="${SCRIPT_DIR}/.emp_http_ready_${$}.txt"
  # Read dummy credentials and ids from test.env
  local du dp gid uid
  du=$(read_env_var EMP_HTTP_USERNAME)
  dp=$(read_env_var EMP_HTTP_PASSWORD)
  gid=$(read_env_var EMP_HTTP_GROUP_ID)
  uid=$(read_env_var EMP_HTTP_USER_INTERNAL_USERNAME)
  # Start on random localhost port, write base URL to ready file when ready
  # Use pushd/popd to avoid subshell so that $! is set in this shell under 'set -u'
  pushd "${ROOT_DIR}" >/dev/null
  go run ./hack/emp-http-server \
    -listen 127.0.0.1:0 \
    -ready-file "${DUMMY_EMP_HTTP_READY_FILE}" \
    -username "${du}" \
    -password "${dp}" \
    -group "${gid}" \
    -user "${uid}" >/dev/null 2>&1 &
  DUMMY_EMP_HTTP_PID=$!
  popd >/dev/null
  # Wait for ready file to appear and contain URL
  for i in {1..50}; do
    if [[ -s "${DUMMY_EMP_HTTP_READY_FILE}" ]]; then
      DUMMY_EMP_HTTP_BASE=$(cat "${DUMMY_EMP_HTTP_READY_FILE}")
      break
    fi
    sleep 0.1
  done
  if [[ -z "${DUMMY_EMP_HTTP_BASE}" ]]; then
    log_error "Dummy EMP HTTP server did not become ready"
    exit 1
  fi
  log_info "Dummy EMP HTTP base: ${DUMMY_EMP_HTTP_BASE}"
}

stop_dummy_emp_http() {
  if [[ -n "${DUMMY_EMP_HTTP_PID}" ]]; then
    log_step "Stopping dummy Generic HTTP provider server (pid ${DUMMY_EMP_HTTP_PID})"
    kill "${DUMMY_EMP_HTTP_PID}" >/dev/null 2>&1 || true
    wait "${DUMMY_EMP_HTTP_PID}" >/dev/null 2>&1 || true
    DUMMY_EMP_HTTP_PID=""
  fi
  if [[ -n "${DUMMY_EMP_HTTP_READY_FILE}" && -f "${DUMMY_EMP_HTTP_READY_FILE}" ]]; then
    rm -f "${DUMMY_EMP_HTTP_READY_FILE}" || true
    DUMMY_EMP_HTTP_READY_FILE=""
  fi
}

start_dummy_ldap() {
  if [[ "${USE_DUMMY_LDAP}" != "true" ]]; then
    return 0
  fi
  # If using in-cluster dummies, do not start local server
  if [[ "${USE_INCLUSTER_DUMMIES}" == "true" ]]; then
    return 0
  fi
  if [[ -n "${DUMMY_LDAP_PID}" ]]; then
    return 0
  fi
  log_step "Starting dummy LDAP server"
  DUMMY_LDAP_READY_FILE="${SCRIPT_DIR}/.ldap_ready_${$}.txt"
  pushd "${ROOT_DIR}" >/dev/null
  go run ./hack/ldap-testserver \
    -listen 127.0.0.1:0 \
    -ready-file "${DUMMY_LDAP_READY_FILE}" >/dev/null 2>&1 &
  DUMMY_LDAP_PID=$!
  popd >/dev/null
  for i in {1..50}; do
    if [[ -s "${DUMMY_LDAP_READY_FILE}" ]]; then
      DUMMY_LDAP_BASE=$(cat "${DUMMY_LDAP_READY_FILE}")
      break
    fi
    sleep 0.1
  done
  if [[ -z "${DUMMY_LDAP_BASE}" ]]; then
    log_error "Dummy LDAP server did not become ready"
    exit 1
  fi
  log_info "Dummy LDAP host: ${DUMMY_LDAP_BASE}"
}

stop_dummy_ldap() {
  if [[ -n "${DUMMY_LDAP_PID}" ]]; then
    log_step "Stopping dummy LDAP server (pid ${DUMMY_LDAP_PID})"
    kill "${DUMMY_LDAP_PID}" >/dev/null 2>&1 || true
    wait "${DUMMY_LDAP_PID}" >/dev/null 2>&1 || true
    DUMMY_LDAP_PID=""
  fi
  if [[ -n "${DUMMY_LDAP_READY_FILE}" && -f "${DUMMY_LDAP_READY_FILE}" ]]; then
    rm -f "${DUMMY_LDAP_READY_FILE}" || true
    DUMMY_LDAP_READY_FILE=""
  fi
}

cmd_install() {
  section_begin "Install repo-guard Helm release (${HELM_RELEASE})"
  check_prereqs

  # Optionally start local dummy EMP HTTP server
  start_dummy_emp_http
  # Optionally start local dummy LDAP server
  start_dummy_ldap

  # Create namespaces if missing
  log_step "Ensuring namespaces exist: ${NAMESPACE}, ${SECONDARY_NAMESPACE}"
  kubectl get ns "${NAMESPACE}" >/dev/null 2>&1 || kubectl create ns "${NAMESPACE}"
  kubectl get ns "${SECONDARY_NAMESPACE}" >/dev/null 2>&1 || kubectl create ns "${SECONDARY_NAMESPACE}"

  # If requested, build/import and deploy in-cluster dummy servers and set base URLs
  if [[ "${USE_INCLUSTER_DUMMIES}" == "true" ]]; then
    if [[ "${USE_DUMMY_EMP_HTTP}" == "true" ]]; then
      build_import_dummy_emp_image
      deploy_incluster_emp_http
      # Set base URL for gen-values.sh to use
      DUMMY_EMP_HTTP_BASE="http://emp-http.${NAMESPACE}.svc.cluster.local:18080"
      log_info "Using in-cluster EMP HTTP dummy at ${DUMMY_EMP_HTTP_BASE}"
    fi
    if [[ "${USE_DUMMY_LDAP}" == "true" ]]; then
      build_import_dummy_ldap_image
      deploy_incluster_ldap
      # LDAP must include scheme to avoid ldaps:// default
      DUMMY_LDAP_BASE="ldap://ldap-dummy.${NAMESPACE}.svc.cluster.local:1389"
      log_info "Using in-cluster LDAP dummy at ${DUMMY_LDAP_BASE}"
    fi
    if [[ "${USE_MOCK_GITHUB}" == "true" ]]; then
      build_import_mock_github_image
      deploy_incluster_mock_github
      MOCK_GITHUB_BASE="http://github-mock.${NAMESPACE}.svc.cluster.local:8080"
      log_info "Using in-cluster mock GitHub API at ${MOCK_GITHUB_BASE}"
    fi
  fi

  # Apply external CRD(s): Greenhouse Team CRD
  log_step "Applying Greenhouse Team CRD"
  kubectl apply -f "${ROOT_DIR}/config/crd/external/greenhouse.sap_teams.yaml"

  # Ensure Prometheus Operator CRDs (PodMonitor, PrometheusRule) exist for monitoring templates
  # These come from kube-prometheus-stack upstream CRDs
  log_step "Ensuring Prometheus Operator CRDs (PodMonitor, PrometheusRule) are installed"
  kubectl apply -f "https://raw.githubusercontent.com/prometheus-community/helm-charts/refs/heads/main/charts/kube-prometheus-stack/charts/crds/crds/crd-podmonitors.yaml" || true
  kubectl apply -f "https://raw.githubusercontent.com/prometheus-community/helm-charts/refs/heads/main/charts/kube-prometheus-stack/charts/crds/crds/crd-prometheusrules.yaml" || true

  # Generate values from test.env
  log_step "Generating Helm values from test.env"
  cmd_gen_values

  # Pre-create Greenhouse Team CRs before installing repo-guard (as requested)
  # Read team names from env and apply them so GithubTeam can reference them immediately
  GH_TEAM1=$(read_env_var TEAM_1)
  GH_TEAM2=$(read_env_var TEAM_2)
  GH_OWNER_TEAM=$(read_env_var ORGANIZATION_OWNER_TEAM)
  # Repo default teams (ensure Greenhouse Teams exist if these are GH-backed)
  DEF_PUB_PULL=$(read_env_var DEFAULT_PUBLIC_PULL_TEAM)
  DEF_PUB_PUSH=$(read_env_var DEFAULT_PUBLIC_PUSH_TEAM)
  DEF_PUB_ADMIN=$(read_env_var DEFAULT_PUBLIC_ADMIN_TEAM)
  DEF_PRIV_PULL=$(read_env_var DEFAULT_PRIVATE_PULL_TEAM)
  DEF_PRIV_PUSH=$(read_env_var DEFAULT_PRIVATE_PUSH_TEAM)
  DEF_PRIV_ADMIN=$(read_env_var DEFAULT_PRIVATE_ADMIN_TEAM)
  CUSTOM_PRIV_TEAM=$(read_env_var CUSTOM_PRIVATE_REPO_TEAM)
  if [[ -n "$GH_TEAM1" ]]; then
    log_step "Ensuring Greenhouse Team CR exists: ${GH_TEAM1} in both namespaces"
    apply_greenhouse_team "$GH_TEAM1" "${NAMESPACE}" || true
    apply_greenhouse_team "$GH_TEAM1" "${SECONDARY_NAMESPACE}" || true
  fi
  if [[ -n "$GH_TEAM2" ]]; then
    log_step "Ensuring Greenhouse Team CR exists: ${GH_TEAM2} in both namespaces"
    apply_greenhouse_team "$GH_TEAM2" "${NAMESPACE}" || true
    apply_greenhouse_team "$GH_TEAM2" "${SECONDARY_NAMESPACE}" || true
  fi
  if [[ -n "$GH_OWNER_TEAM" ]]; then
    log_step "Ensuring Greenhouse Team CR exists: ${GH_OWNER_TEAM} (owner team) in both namespaces"
    apply_greenhouse_team "$GH_OWNER_TEAM" "${NAMESPACE}" || true
    apply_greenhouse_team "$GH_OWNER_TEAM" "${SECONDARY_NAMESPACE}" || true
  fi
  for t in "$DEF_PUB_PULL" "$DEF_PUB_PUSH" "$DEF_PUB_ADMIN" "$DEF_PRIV_PULL" "$DEF_PRIV_PUSH" "$DEF_PRIV_ADMIN" "$CUSTOM_PRIV_TEAM"; do
    [[ -z "$t" ]] && continue
    # avoid re-applying for ones we already ensured (TEAM_1, TEAM_2, OWNER)
    if [[ "$t" != "$GH_TEAM1" && "$t" != "$GH_TEAM2" && "$t" != "$GH_OWNER_TEAM" ]]; then
      log_step "Ensuring Greenhouse Team CR exists: ${t} (repo default/assignment)"
      apply_greenhouse_team "$t" || true
    fi
  done

  # Install/upgrade Helm release (CRDs under chart/crds will be installed by Helm)
  log_step "Installing Helm chart ${HELM_RELEASE} in namespace ${NAMESPACE}"
  # If Prometheus Operator CRDs are not installed, disable PrometheusRule/PodMonitor templates
  HELM_EXTRA_ARGS=()
  if ! kubectl get crd podmonitors.monitoring.coreos.com >/dev/null 2>&1 || \
     ! kubectl get crd prometheusrules.monitoring.coreos.com >/dev/null 2>&1; then
    log_info "Prometheus Operator CRDs not found; disabling monitoring templates for install"
    HELM_EXTRA_ARGS+=(--set monitoring.enabled=false --set monitoring.podMonitor.enabled=false)
  fi
  helm upgrade --install "${HELM_RELEASE}" "${CHART_PATH}" \
    --namespace "${NAMESPACE}" \
    -f "${VALUES_OUT}" \
    --set manager.image.repository="${E2E_IMAGE_REPO}" \
    --set manager.image.tag="${E2E_IMAGE_TAG}" \
    ${HELM_EXTRA_ARGS[@]:-} \
    --create-namespace \
    --wait --timeout 5m

  log_step "Applying resources to SECONDARY_NAMESPACE: ${SECONDARY_NAMESPACE}"
  # We use the same values but only for resources, operator is already in NAMESPACE
  # We use helm template to avoid another Helm release tracking.
  helm template "${HELM_RELEASE}-res" "${CHART_PATH}" \
    --namespace "${SECONDARY_NAMESPACE}" \
    -f "${VALUES_OUT}" \
    --set manager.enabled=false \
    ${HELM_EXTRA_ARGS[@]:-} \
    | kubectl apply -n "${SECONDARY_NAMESPACE}" -f -
  section_end
}

cmd_install_dry_run() {
  section_begin "Helm install DRY-RUN (${HELM_RELEASE})"
  check_prereqs
  # In default mode, start the dummy EMP HTTP server so values get a valid endpoint
  start_dummy_emp_http
  # And start dummy LDAP to override LDAP host
  start_dummy_ldap
  # Generate values from test.env to reflect current env (will pick up DUMMY_EMP_HTTP_BASE)
  cmd_gen_values

  log_step "Helm install DRY-RUN for ${HELM_RELEASE} in namespace ${NAMESPACE}"
  log_info "Rendering manifests with --dry-run --debug so you can inspect output"

  HELM_EXTRA_ARGS=()
  # Optionally disable monitoring if Prometheus CRDs are not present, to avoid noise
  if ! kubectl get crd podmonitors.monitoring.coreos.com >/dev/null 2>&1 || \
     ! kubectl get crd prometheusrules.monitoring.coreos.com >/dev/null 2>&1; then
    HELM_EXTRA_ARGS+=(--set monitoring.enabled=false --set monitoring.podMonitor.enabled=false)
  fi

  # If Prometheus Operator CRDs are not installed, disable PrometheusRule/PodMonitor templates
  HELM_EXTRA_ARGS=()
  if ! kubectl get crd podmonitors.monitoring.coreos.com >/dev/null 2>&1 || \
     ! kubectl get crd prometheusrules.monitoring.coreos.com >/dev/null 2>&1; then
    log_info "Prometheus Operator CRDs not found; disabling monitoring templates for dry-run"
    HELM_EXTRA_ARGS+=(--set monitoring.enabled=false --set monitoring.podMonitor.enabled=false)
  fi
  helm upgrade --install "${HELM_RELEASE}" "${CHART_PATH}" \
    --namespace "${NAMESPACE}" \
    -f "${VALUES_OUT}" \
    --set manager.image.repository="${E2E_IMAGE_REPO}" \
    --set manager.image.tag="${E2E_IMAGE_TAG}" \
    ${HELM_EXTRA_ARGS[@]:-} \
    --create-namespace \
    --dry-run --debug
  # Stop dummy server right after rendering (if it was started)
  stop_dummy_emp_http
  stop_dummy_ldap
  section_end
}

cmd_test() {
  section_begin "E2E tests"
  check_prereqs
  ensure_test_context_or_confirm
  log_step "Running E2E checks in namespace ${NAMESPACE}"

  # Final status reporting with emojis for this test run
  # Set a trap to print a concise failure summary on the first error
  trap 'echo "[$(ts)] ❌  E2E tests FAILED — see logs above for details" >&2; exit 1' ERR

  # 1) Ensure CRDs are present
  log_step "Checking required CRDs exist"
  for crd in githubs.repo-guard.cloudoperators.dev githuborganizations.repo-guard.cloudoperators.dev githubteams.repo-guard.cloudoperators.dev githubteamrepositories.repo-guard.cloudoperators.dev githubaccountlinks.repo-guard.cloudoperators.dev staticmemberproviders.repo-guard.cloudoperators.dev ldapgroupproviders.repo-guard.cloudoperators.dev genericexternalmemberproviders.repo-guard.cloudoperators.dev; do
    echo -n "Checking CRD $crd ... "
    kubectl get crd "$crd" >/dev/null
    echo OK
  done

  # 2) Ensure core resources exist (Github, Organization, Teams) in both namespaces
  for ns in "${NAMESPACE}" "${SECONDARY_NAMESPACE}"; do
    log_step "Listing Github resources in ${ns}"
    kubectl -n "${ns}" get github -o wide || true

    log_step "Listing GithubOrganization resources in ${ns}"
    kubectl -n "${ns}" get githuborganization -o wide || true

    log_step "Listing GithubTeam resources in ${ns}"
    kubectl -n "${ns}" get githubteam -o wide || true
  done

  # 3) Verify statuses fields exist (non-empty where available)
  # We only check that the .status is present; the controller may still be reconciling.
  log_step "Verifying status fields (best-effort)"
  for ns in "${NAMESPACE}" "${SECONDARY_NAMESPACE}"; do
    kubectl -n "${ns}" get github -o json | jq -e '.items | length >= 1' >/dev/null 2>&1 || { echo "No Github resources found in ${ns}"; exit 1; }
    # If jq is not available, skip deep checks
    if command -v jq >/dev/null 2>&1; then
      local github_statuses
      github_statuses=$(kubectl -n "${ns}" get github -o json | jq -r '.items[] | "Github in \(.metadata.namespace): \(.metadata.name) state=\(.status.state // "")"')
      echo "$github_statuses"
      if echo "$github_statuses" | grep -q "state=failed"; then
        echo "ERROR: One or more Github resources in ${ns} are in 'failed' state. Check controller logs." >&2
        kubectl -n "${NAMESPACE}" logs -l control-plane=controller-manager --tail=100 >&2 || true
        exit 1
      fi
      kubectl -n "${ns}" get githuborganization -o json 2>/dev/null | jq -r '.items[]? | "GithubOrganization in \(.metadata.namespace): \(.metadata.name) state=\(.status.orgStatus // "")"' || true
      kubectl -n "${ns}" get githubteam -o json 2>/dev/null | jq -r '.items[]? | "GithubTeam in \(.metadata.namespace): \(.metadata.name) state=\(.status.teamStatus // "")"' || true
    else
      echo "jq not found; skipping JSON status checks for ${ns}"
    fi
  done

  # 4) Metrics check: port-forward one manager pod and curl metrics (robust, no SIGPIPE noise)
  log_step "Checking metrics endpoint"
  POD=$(kubectl -n "${NAMESPACE}" get pods -l control-plane=controller-manager -o jsonpath='{.items[0].metadata.name}')
  kubectl -n "${NAMESPACE}" port-forward "pod/${POD}" 9443:9443 >/dev/null 2>&1 & PF_PID=$!
  trap 'kill ${PF_PID:-} >/dev/null 2>&1 || true' EXIT
  sleep 3
  METRICS=""
  for i in 1 2 3 4 5; do
    METRICS=$(curl -fsS http://127.0.0.1:9443/metrics || true)
    [[ -n "$METRICS" ]] && break
    sleep 1
  done
  echo "Sample metrics lines:"
  MET_FILE=$(mktemp)
  # Write once, then read with grep/head to avoid SIGPIPE on printf
  printf "%s" "$METRICS" >"$MET_FILE"
  grep -E "^#|repoguard|controller_runtime_|repo_guard_" "$MET_FILE" | head -n 20 || true
  if grep -qE "controller_runtime_|repo_guard_" "$MET_FILE"; then
    echo "Metrics endpoint looks healthy"
  else
    echo "Metrics endpoint not responsive" >&2
    rm -f "$MET_FILE"
    exit 1
  fi
  rm -f "$MET_FILE"


  # 5) Validate GitHub side using GitHub App installation token (basic checks)
  log_step "Validating GitHub resources via API"
  GITHUB_API=$(read_env_var GITHUB_V3_API_URL)
  ORG=$(read_env_var ORGANIZATION)
  TEAM_1=$(read_env_var TEAM_1)
  TEAM_2=$(read_env_var TEAM_2)
  OWNER_TEAM=$(read_env_var ORGANIZATION_OWNER_TEAM)
  LDAP_TEAM=$(read_env_var LDAP_GROUP_PROVIDER_TEAM_NAME)
  STATIC_TEAM=$(read_env_var EMP_STATIC_TEAM_NAME)
  HTTP_TEAM=$(read_env_var EMP_HTTP_TEAM_NAME)

  # In mock mode, point API checks at the in-cluster mock server (via port-forward
  # from localhost) and use a dummy token.  The mock server responds to the same
  # API paths as the real GitHub, so all checks below work unchanged.
  if [[ "${USE_MOCK_GITHUB}" == "true" ]]; then
    GITHUB_MOCK_PF_PID=""
    MOCK_LOCAL_PORT=19080
    log_step "Port-forwarding mock GitHub API server to localhost:${MOCK_LOCAL_PORT}"
    kubectl -n "${NAMESPACE}" port-forward svc/github-mock "${MOCK_LOCAL_PORT}:8080" >/dev/null 2>&1 &
    GITHUB_MOCK_PF_PID=$!
    trap 'kill ${GITHUB_MOCK_PF_PID:-} >/dev/null 2>&1 || true; kill ${PF_PID:-} >/dev/null 2>&1 || true' EXIT
    sleep 2
    GITHUB_API="http://localhost:${MOCK_LOCAL_PORT}/api/v3"
    GITHUB_TOKEN="mock-token"
    log_info "Mock GitHub API available at ${GITHUB_API}"
  else
    # Live mode: obtain a short-lived GitHub App installation token
    GITHUB_TOKEN=$(github_get_installation_token) || {
      echo "GITHUB_TOKEN could not be obtained via GitHub App; skipping GitHub API checks" >&2
      GITHUB_TOKEN=""
    }
  fi

  if [[ -z "$GITHUB_TOKEN" ]]; then
    echo "GITHUB_TOKEN not available; skipping GitHub API checks" >&2
  else
    authHeader=( -H "Authorization: token ${GITHUB_TOKEN}" -H "Accept: application/vnd.github+json" )
    echo "Checking organization ${ORG} accessibility"
    http_status=$(curl -sS -o /tmp/org.json -w "%{http_code}" "${GITHUB_API}/orgs/${ORG}" "${authHeader[@]}")
    if [[ "$http_status" != "200" ]]; then
      echo "GitHub org check failed: HTTP ${http_status}" >&2
      cat /tmp/org.json >&2 || true
      exit 1
    fi

    # Require that defined teams exist (best-effort, might take a few seconds to propagate)
    local max_retries=10
    local retry_count=0
    while (( retry_count < max_retries )); do
      local missing_any=false
      echo "Fetching teams for org ${ORG} (attempt $((retry_count + 1))/${max_retries})"
      http_status=$(curl -sS -o /tmp/teams.json -w "%{http_code}" "${GITHUB_API}/orgs/${ORG}/teams?per_page=100" "${authHeader[@]}")
      if [[ "$http_status" != "200" ]]; then
        echo "GitHub team list failed: HTTP ${http_status}" >&2
        cat /tmp/teams.json >&2 || true
        exit 1
      fi
      TEAMS_JSON=$(cat /tmp/teams.json)
      for t in "$TEAM_1" "$TEAM_2" "$OWNER_TEAM" "$LDAP_TEAM" "$STATIC_TEAM" "$HTTP_TEAM"; do
        [[ -z "$t" ]] && continue
        if command -v jq >/dev/null 2>&1; then
          t_lc=$(printf "%s" "$t" | tr '[:upper:]' '[:lower:]')
          if ! printf "%s" "$TEAMS_JSON" | jq -r '.[] | [.slug, .name] | .[]' | tr '[:upper:]' '[:lower:]' | grep -qx "$t_lc"; then
            missing_any=true; break
          fi
        else
          pattern="\"slug\"[[:space:]]*:[[:space:]]*\"$t\"|\"name\"[[:space:]]*:[[:space:]]*\"$t\""
          if ! echo "$TEAMS_JSON" | grep -qiE "$pattern"; then
            missing_any=true; break
          fi
        fi
      done
      if [[ "$missing_any" == "false" ]]; then
        echo "GitHub team presence verified"
        break
      fi
      (( retry_count++ ))
      if (( retry_count < max_retries )); then
        echo "Some teams missing in GitHub, retrying in 5s..."
        sleep 5
      else
        echo "Timeout: some teams still missing in GitHub" >&2
        exit 1
      fi
    done
  fi

  echo "E2E checks completed"
  # Run the Greenhouse Team membership scenario as part of e2e-test unless skipped
  if [[ "${E2E_SKIP_TEAMS:-false}" == "true" ]]; then
    echo "E2E_SKIP_TEAMS=true set; skipping Greenhouse Team membership scenario"
    # Clear failure trap and report success before exiting this command
    trap - ERR
    echo "[$(ts)] ✅  E2E tests completed successfully 🎉"
    return 0
  fi

  echo "Running e2e scenarios (owner + provider-backed + repository)"
  ensure_jq
  wait_for_controller_readiness
  # Per requested order: owner first, then provider-backed tests, then repo tests
  run_owner_scenario
  run_provider_scenarios
  run_repository_scenarios
  run_ruleset_scenario
  run_selector_dryrun_scenario

  # All steps completed successfully — clear failure trap and print success summary
  trap - ERR
  echo "[$(ts)] ✅  E2E tests completed successfully 🎉"
}

# ------------------------------
# Repository scenarios (public/private team permissions)
# ------------------------------

# Create a repository via GitHub API. Args: <name> <private:true|false>
github_create_repo() {
  local name=$1 priv=$2
  # Prefer module-level GITHUB_API/GITHUB_TOKEN (set to mock in mock mode), else read from test.env
  local api="${GITHUB_API:-$(read_env_var GITHUB_V3_API_URL)}"
  local org=$(read_env_var ORGANIZATION)
  local token="${GITHUB_TOKEN:-$(read_env_var GITHUB_TOKEN)}"
  local body
  body=$(jq -nc --arg n "$name" --argjson p $( [[ "$priv" == "true" ]] && echo true || echo false ) '{name:$n, private:$p}')
  curl -sS -o /tmp/repo-create.json -w "%{http_code}" -X POST \
    -H "Authorization: token ${token}" -H "Accept: application/vnd.github+json" \
    -d "$body" \
    "${api}/orgs/${org}/repos"
}

# Fetch repo teams JSON into /tmp/repo-<name>-teams.json; echo HTTP code
github_get_repo_teams_json() {
  local repo=$1
  local api="${GITHUB_API:-$(read_env_var GITHUB_V3_API_URL)}"
  local org=$(read_env_var ORGANIZATION)
  local token="${GITHUB_TOKEN:-$(read_env_var GITHUB_TOKEN)}"
  curl -sS -o "/tmp/repo-${repo}-teams.json" -w "%{http_code}" \
    -H "Authorization: token ${token}" -H "Accept: application/vnd.github+json" \
    "${api}/repos/${org}/${repo}/teams?per_page=100"
}

# Assert a repo has a team with a given permission. Args: <repo> <teamName> <permission>
assert_repo_has_team_permission() {
  local repo=$1 team=$2 perm=$3
  local code
  code=$(github_get_repo_teams_json "$repo")
  if [[ "$code" != "200" ]]; then
    echo "[$(ts)] ERROR: Failed to list teams for repo ${repo} (HTTP ${code})" >&2
    cat "/tmp/repo-${repo}-teams.json" >&2 || true
    return 1
  fi
  if ! jq -e --arg t "$team" --arg p "$perm" '.[] | select((.slug==$t or .name==$t) and (.permission==$p))' "/tmp/repo-${repo}-teams.json" >/dev/null 2>&1; then
    echo "[$(ts)] ERROR: Repo ${repo} missing team '${team}' with permission '${perm}'" >&2
    echo "Teams payload:" >&2
    cat "/tmp/repo-${repo}-teams.json" >&2 || true
    return 1
  fi
  return 0
}

# Wait until GithubOrganization reports some repository team operations OR is complete (best-effort)
wait_for_org_repo_ops() {
  local timeout_sec=${E2E_TIMEOUT:-180}
  local interval=${E2E_INTERVAL:-3}
  local start=$(date +%s)
  local org_name
  org_name=$(get_org_resource_name)
  if [[ -z "$org_name" ]]; then
    echo "[$(ts)] WARN: No GithubOrganization resource found; skipping repo ops wait" >&2
    return 0
  fi

  local PUB=$(read_env_var E2E_REPO_PUBLIC)
  local PRIV=$(read_env_var E2E_REPO_PRIVATE)
  [[ -z "$PUB" ]] && PUB="e2e-pub"
  [[ -z "$PRIV" ]] && PRIV="e2e-priv"
  local TEAM_1=$(read_env_var TEAM_1)
  local TEAM_2=$(read_env_var TEAM_2)
  local OWNER_TEAM=$(read_env_var ORGANIZATION_OWNER_TEAM)

  log_step "Waiting for GithubOrganization repository team operations to appear or status to be complete"
  while true; do
    local org_json
    org_json=$(kubectl -n "${NAMESPACE}" get githuborganization "$org_name" -o json 2>/dev/null) || true
    if [[ -n "$org_json" ]]; then
      local ops_count
      ops_count=$(echo "$org_json" | jq -r '.status.operations.repoOperations | length // 0') || ops_count=0
      local org_status
      org_status=$(echo "$org_json" | jq -r '.status.orgStatus // ""')

      if (( ops_count > 0 )); then
        log_info "Observed ${ops_count} repository team operations"
        return 0
      fi

      if [[ "$org_status" =~ ^[Cc]omplete$ ]]; then
        # If complete, verify that at least one expected permission is already there
        # to be sure we are not just skipping because of a stale complete status
        local code
        code=$(github_get_repo_teams_json "$PUB")
        if [[ "$code" == "200" ]]; then
           if jq -e --arg t "$TEAM_1" '.[] | select(.slug==$t or .name==$t)' "/tmp/repo-${PUB}-teams.json" >/dev/null 2>&1; then
             log_info "GithubOrganization status is complete and repository permissions verified"
             return 0
           fi
        fi
        log_info "GithubOrganization status is complete but repository permissions not yet found (waiting)"
      fi
    fi

    local now=$(date +%s)
    if (( now - start >= timeout_sec )); then
      echo "[$(ts)] WARN: Timeout waiting for repository team operations or complete status (continuing)" >&2
      if [[ -n "$org_json" ]]; then
        local status_info
        status_info=$(echo "$org_json" | jq -r '.status | "orgStatus: \(.orgStatus // "N/A"), timestamp: \(.timestamp // "N/A"), teams: \([.teams[]?] | join(", ")), organizationOwners: \([.organizationOwners[]? | "\(.githubUsername) (\(.id))"] | join(", "))"')
        echo "Status: ${status_info}" >&2
      fi
      return 0
    fi
    sleep "$interval"
  done
}

run_repository_scenarios() {
  ensure_jq
  local ORG=$(read_env_var ORGANIZATION)
  # In mock mode GITHUB_TOKEN is set to "mock-token" by cmd_test; in live mode
  # obtain a short-lived GitHub App installation token.
  local TOKEN="${GITHUB_TOKEN:-}"
  if [[ -z "$TOKEN" ]]; then
    TOKEN=$(github_get_installation_token) || TOKEN=""
  fi
  if [[ -z "$TOKEN" ]]; then
    log_info "Skipping repository scenarios: could not obtain GitHub token"
    return 0
  fi
  GITHUB_TOKEN="$TOKEN"

  local PUB=$(read_env_var E2E_REPO_PUBLIC)
  local PRIV=$(read_env_var E2E_REPO_PRIVATE)
  [[ -z "$PUB" ]] && PUB="e2e-pub"
  [[ -z "$PRIV" ]] && PRIV="e2e-priv"

  local DEF_PUB_PULL=$(read_env_var DEFAULT_PUBLIC_PULL_TEAM)
  local DEF_PUB_PUSH=$(read_env_var DEFAULT_PUBLIC_PUSH_TEAM)
  local DEF_PUB_ADMIN=$(read_env_var DEFAULT_PUBLIC_ADMIN_TEAM)
  local DEF_PRIV_PULL=$(read_env_var DEFAULT_PRIVATE_PULL_TEAM)
  local DEF_PRIV_PUSH=$(read_env_var DEFAULT_PRIVATE_PUSH_TEAM)
  local DEF_PRIV_ADMIN=$(read_env_var DEFAULT_PRIVATE_ADMIN_TEAM)
  local CUSTOM_PRIV_TEAM=$(read_env_var CUSTOM_PRIVATE_REPO_TEAM)
  local CUSTOM_PRIV_PERMISSION=$(read_env_var CUSTOM_PRIVATE_REPO_PERMISSION)
  [[ -z "$CUSTOM_PRIV_PERMISSION" ]] && CUSTOM_PRIV_PERMISSION="push"

  log_step "Repository scenario: creating public repo '${PUB}' and private repo '${PRIV}'"
  local code
  code=$(github_create_repo "$PUB" false)
  if [[ "$code" != "201" && "$code" != "422" ]]; then
    echo "[$(ts)] ERROR: Failed to create public repo ${PUB} (HTTP ${code})" >&2
    cat /tmp/repo-create.json >&2 || true
    exit 1
  fi
  code=$(github_create_repo "$PRIV" true)
  if [[ "$code" != "201" && "$code" != "422" ]]; then
    echo "[$(ts)] ERROR: Failed to create private repo ${PRIV} (HTTP ${code})" >&2
    cat /tmp/repo-create.json >&2 || true
    exit 1
  fi

  wait_for_controller_readiness
  wait_for_org_repo_ops

  log_step "Validating team permissions on public repo '${PUB}'"
  [[ -n "$DEF_PUB_PULL" ]] && assert_repo_has_team_permission "$PUB" "$DEF_PUB_PULL" pull
  [[ -n "$DEF_PUB_PUSH" ]] && assert_repo_has_team_permission "$PUB" "$DEF_PUB_PUSH" push
  [[ -n "$DEF_PUB_ADMIN" ]] && assert_repo_has_team_permission "$PUB" "$DEF_PUB_ADMIN" admin

  log_step "Validating team permissions on private repo '${PRIV}'"
  [[ -n "$DEF_PRIV_PULL" ]] && assert_repo_has_team_permission "$PRIV" "$DEF_PRIV_PULL" pull
  [[ -n "$DEF_PRIV_PUSH" ]] && assert_repo_has_team_permission "$PRIV" "$DEF_PRIV_PUSH" push
  [[ -n "$DEF_PRIV_ADMIN" ]] && assert_repo_has_team_permission "$PRIV" "$DEF_PRIV_ADMIN" admin
  if [[ -n "$CUSTOM_PRIV_TEAM" ]]; then
    assert_repo_has_team_permission "$PRIV" "$CUSTOM_PRIV_TEAM" "$CUSTOM_PRIV_PERMISSION"
  fi

  if [[ "${E2E_KEEP:-true}" != "true" ]]; then
    log_step "Cleaning up test repositories"
    local del
    del=$(github_delete_repo "$PUB")
    if [[ "$del" != "204" && "$del" != "200" && "$del" != "404" ]]; then
      echo "[$(ts)] WARN: Deleting repo ${ORG}/${PUB} returned HTTP ${del}" >&2
      cat /tmp/delrepo.json >&2 || true
    fi
    del=$(github_delete_repo "$PRIV")
    if [[ "$del" != "204" && "$del" != "200" && "$del" != "404" ]]; then
      echo "[$(ts)] WARN: Deleting repo ${ORG}/${PRIV} returned HTTP ${del}" >&2
      cat /tmp/delrepo.json >&2 || true
    fi
  else
    log_info "E2E_KEEP=true; repositories ${PUB}, ${PRIV} are kept"
  fi

  log_step "Repository scenarios completed"
}

usage() {
  cat <<EOF
Usage: $0 <command>
Commands:
  up        Create k3d cluster
  down      Delete k3d cluster
  install-crds  Install only repo-guard CRDs into the cluster
  install   Generate values and install Helm chart
  test      Run basic runtime checks
  teams     Run Greenhouse Team scenario (status-driven membership)
  image-build  Build the repo-guard image locally (no cluster ops)
  github-cleanup  Delete e2e-created GitHub teams and (optionally) repositories

Environment:
  K3D_CLUSTER   Cluster name (default: ${K3D_CLUSTER})
  NAMESPACE     Namespace (default: ${NAMESPACE})
  HELM_RELEASE  Helm release name (default: ${HELM_RELEASE})
  CHART_PATH    Path to chart (default: ${CHART_PATH})
  VALUES_OUT    Generated values path (default: ${VALUES_OUT})
  CONTAINER_TOOL Container CLI to build image (default: ${CONTAINER_TOOL})
  E2E_IMAGE_REPO Image repository for manager (default: ${E2E_IMAGE_REPO})
  E2E_IMAGE_TAG  Image tag for manager (default: ${E2E_IMAGE_TAG})
  E2E_IMAGE      Full image ref (overrides repo+tag) (default: ${E2E_IMAGE})
  E2E_SKIP_BUILD If true, skip image build on up (default: false)
  E2E_SKIP_IMPORT If true, skip k3d image import on up (default: false)
  # github-cleanup flags:
  E2E_DRY_RUN           Dry run; print planned deletions only (default: false)
  E2E_CLEANUP_REPOS     Also delete repositories (requires delete_repo scope) (default: true)
  E2E_REPO_PREFIX       Only delete repos whose name starts with this prefix (required when E2E_CLEANUP_REPOS=true) (default: e2e)
EOF
}

# ===== Pretty logging helpers (Bash 3 compatible) =====
# Toggle via env: E2E_NO_COLOR=1, E2E_NO_EMOJI=1, E2E_COMPACT=1

supports_color() {
  # Disable on non-tty or when NO_COLOR/E2E_NO_COLOR set (use ${VAR-} for set -u safety)
  if [ -n "${E2E_NO_COLOR-}" ] || [ -n "${NO_COLOR-}" ]; then return 1; fi
  [ -t 1 ] || return 1
  return 0
}

# Initialize colors (use variables, no arrays to keep Bash 3.2 compat)
init_colors() {
  if supports_color; then
    C_RESET='\033[0m'
    C_BOLD='\033[1m'
    C_DIM='\033[2m'
    C_CYAN='\033[36m'
    C_GREEN='\033[32m'
    C_YELLOW='\033[33m'
    C_RED='\033[31m'
    C_MAGENTA='\033[35m'
    C_BLUE='\033[34m'
  else
    C_RESET=''
    C_BOLD=''
    C_DIM=''
    C_CYAN=''
    C_GREEN=''
    C_YELLOW=''
    C_RED=''
    C_MAGENTA=''
    C_BLUE=''
  fi
}

init_emojis() {
  if [ -n "${E2E_NO_EMOJI-}" ]; then
    EMJ_OK='[OK]'
    EMJ_FAIL='[X]'
    EMJ_STEP='>'
    EMJ_SECTION='*'
    EMJ_INFO='i'
  else
    EMJ_OK='✅'
    EMJ_FAIL='❌'
    EMJ_STEP='👉'
    EMJ_SECTION='📦'
    EMJ_INFO='ℹ️'
  fi
}

# Horizontal rule and banners
hr() {
  # Usage: hr "Title" (optional)
  # use ${1-} to avoid "unbound variable" when called without args under set -u
  local title="${1-}"
  local line="────────────────────────────────────────────────────────"
  if [ -n "$title" ]; then
    printf "%b%s %s %s%b\n" "$C_DIM" "$line" "$title" "$line" "$C_RESET"
  else
    printf "%b%s%b\n" "$C_DIM" "$line$line" "$C_RESET"
  fi
}

banner() {
  # Usage: banner "Title"
  # use ${1-} for set -u safety
  local title="${1-}"
  printf "%b%s %s %s%b\n" "$C_BOLD$C_BLUE" "====" "$title" "====" "$C_RESET"
}

ts() {
  date +"%Y-%m-%d %H:%M:%S"
}

log_info() {
  echo "[$(ts)] INFO: $*" >&2
}

log_step() {
  echo "[$(ts)] $EMJ_STEP $*" >&2
}

log_expect() {
  echo "[$(ts)] EXPECT: $*" >&2
}

log_observe() {
  echo "[$(ts)] OBSERVED: $*" >&2
}

SECTION_TITLE=""
SECTION_START_TS=0

section_begin() {
  SECTION_TITLE="$1"
  SECTION_START_TS=$(date +%s)
  hr
  printf "%b%s %s%b\n" "$C_BOLD$C_CYAN" "$EMJ_SECTION" "$SECTION_TITLE" "$C_RESET"
  hr
}

section_end() {
  local end=$(date +%s)
  local dur=$(( end - SECTION_START_TS ))
  printf "%b%s Completed in %ss%b\n" "$C_DIM" "$EMJ_OK" "$dur" "$C_RESET"
  hr
}

# Initialize styles once
init_colors
init_emojis

cmd_install_crds() {
  section_begin "Install repo-guard CRDs"
  check_prereqs
  # Ensure cluster exists
  cmd_up
  log_step "Installing repo-guard CRDs from ${CHART_PATH}/crds"
  kubectl apply -f "${CHART_PATH}/crds"
  section_end
}

# ------------------------------
# GitHub App installation token
# ------------------------------

# Generate a short-lived GitHub App installation token using the App's private
# key + integration ID (for the JWT) and the installation ID for the token
# exchange.  Prints the token to stdout on success; exits non-zero on failure.
#
# Required env / test.env values:
#   GITHUB_PRIVATE_KEY      – RSA PEM private key for the GitHub App
#   GITHUB_INTEGRATION_ID   – GitHub App ID (numeric)
#   GITHUB_INSTALLATION_ID  – Installation ID for the target org
#   GITHUB_V3_API_URL        – GitHub API base URL
#
# Implementation note: JWT generation is done entirely with openssl + standard
# POSIX tools; no extra dependencies (Python, jq for signing) are needed.
github_get_installation_token() {
  local integration_id installation_id api private_key_pem

  # Read values preferring process environment (TEST_* prefix first, then plain),
  # falling back to test.env via read_env_var.  This mirrors the convention used
  # by gen-values.sh and the nightly workflow (TEST_GITHUB_PRIVATE_KEY env var).
  _read_app_var() {
    local name=$1 v=""
    # 1. TEST_<name> from env
    eval "v=\"\${TEST_${name}:-}\""
    [[ -n "$v" ]] && { printf '%s' "$v"; return; }
    # 2. plain <name> from env
    eval "v=\"\${${name}:-}\""
    [[ -n "$v" ]] && { printf '%s' "$v"; return; }
    # 3. test.env file
    read_env_var "$name"
  }

  integration_id=$(_read_app_var GITHUB_INTEGRATION_ID)
  installation_id=$(_read_app_var GITHUB_INSTALLATION_ID)
  api="${GITHUB_API:-$(_read_app_var GITHUB_V3_API_URL)}"
  # Strip trailing slash for consistent URL construction
  api="${api%/}"
  private_key_pem=$(_read_app_var GITHUB_PRIVATE_KEY)

  # Normalize literal \n sequences (GitHub Actions injects multiline secrets this way)
  if [[ "$private_key_pem" == *'\\n'* ]]; then
    private_key_pem=$(printf '%b' "$private_key_pem")
  fi

  if [[ -z "$integration_id" || -z "$installation_id" || -z "$private_key_pem" ]]; then
    echo "[$(ts)] ERROR: GITHUB_INTEGRATION_ID, GITHUB_INSTALLATION_ID, and GITHUB_PRIVATE_KEY must be set for GitHub App token generation" >&2
    return 1
  fi

  # --- Build JWT ---
  local now iat exp header payload sig jwt

  now=$(date +%s)
  iat=$(( now - 60 ))        # issued 60 s in the past to allow clock skew
  exp=$(( now + 540 ))       # expires in 9 minutes (max is 10 min)

  # base64url-encode without padding
  b64url() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }

  header=$(printf '{"alg":"RS256","typ":"JWT"}' | b64url)
  payload=$(printf '{"iat":%d,"exp":%d,"iss":"%s"}' "$iat" "$exp" "$integration_id" | b64url)

  # Write private key to a temp file so openssl dgst can read it
  local key_file
  key_file=$(mktemp /tmp/gh-app-key.XXXXXX.pem)
  # shellcheck disable=SC2064
  trap "rm -f '${key_file}'" RETURN
  printf '%s' "$private_key_pem" > "$key_file"

  sig=$(printf '%s.%s' "$header" "$payload" \
        | openssl dgst -sha256 -sign "$key_file" \
        | b64url)

  jwt="${header}.${payload}.${sig}"
  rm -f "$key_file"

  # --- Exchange JWT for installation token ---
  local token_json http_code
  http_code=$(curl -sS -o /tmp/gh-installation-token.json -w "%{http_code}" \
    -X POST \
    -H "Authorization: Bearer ${jwt}" \
    -H "Accept: application/vnd.github+json" \
    "${api}/app/installations/${installation_id}/access_tokens")

  if [[ "$http_code" != "201" ]]; then
    echo "[$(ts)] ERROR: Failed to get GitHub App installation token (HTTP ${http_code})" >&2
    cat /tmp/gh-installation-token.json >&2 || true
    return 1
  fi

  local token
  token=$(jq -r '.token // empty' /tmp/gh-installation-token.json)
  if [[ -z "$token" ]]; then
    echo "[$(ts)] ERROR: Installation token response missing .token field" >&2
    cat /tmp/gh-installation-token.json >&2 || true
    return 1
  fi

  printf '%s' "$token"
}

# ------------------------------
# GitHub cleanup (teams/repos)
# ------------------------------

github_delete_team() {
  local team_slug=$1
  local api org token
  api="${GITHUB_API:-$(read_env_var GITHUB_V3_API_URL)}"
  org=$(read_env_var ORGANIZATION)
  token="${GITHUB_TOKEN:-$(read_env_var GITHUB_TOKEN)}"
  curl -sS -o /tmp/delteam.json -w "%{http_code}" -X DELETE \
    -H "Authorization: token ${token}" -H "Accept: application/vnd.github+json" \
    "${api}/orgs/${org}/teams/${team_slug}"
}

github_list_repos_json() {
  local api="${GITHUB_API:-$(read_env_var GITHUB_V3_API_URL)}"
  local org
  org=$(read_env_var ORGANIZATION)
  local token="${GITHUB_TOKEN:-$(read_env_var GITHUB_TOKEN)}"
  local page=1 all="[]" batch code
  while true; do
    code=$(curl -sS -o /tmp/repos_page.json -w "%{http_code}" \
      -H "Authorization: token ${token}" -H "Accept: application/vnd.github+json" \
      "${api}/orgs/${org}/repos?per_page=100&page=${page}")
    if [[ "$code" != "200" ]]; then
      echo "$code"
      return
    fi
    batch=$(cat /tmp/repos_page.json)
    if [[ "$(echo "$batch" | jq 'length')" == "0" ]]; then
      break
    fi
    all=$(echo "$all" "$batch" | jq -s 'add')
    ((page++))
  done
  echo "$all" > /tmp/repos.json
  echo "200"
}

github_delete_repo() {
  local repo_name=$1
  local api="${GITHUB_API:-$(read_env_var GITHUB_V3_API_URL)}"
  local org=$(read_env_var ORGANIZATION)
  local token="${GITHUB_TOKEN:-$(read_env_var GITHUB_TOKEN)}"
  curl -sS -o /tmp/delrepo.json -w "%{http_code}" -X DELETE \
    -H "Authorization: token ${token}" -H "Accept: application/vnd.github+json" \
    "${api}/repos/${org}/${repo_name}"
}

cmd_github_cleanup() {
  ensure_jq
  local token org
  org=$(read_env_var ORGANIZATION)
  if [[ -z "$org" ]]; then
    echo "ERROR: ORGANIZATION must be set in ${ENV_FILE_DEFAULT} for cleanup." >&2
    exit 1
  fi

  # Obtain a short-lived GitHub App installation token; fall back to GITHUB_TOKEN
  # (PAT) only when App credentials are absent (e.g. local dev without App setup).
  log_step "Obtaining GitHub token for cleanup"
  token=$(github_get_installation_token 2>&1) || {
    token=$(read_env_var GITHUB_TOKEN)
    if [[ -z "$token" ]]; then
      echo "ERROR: Could not obtain GitHub App installation token and GITHUB_TOKEN is not set." >&2
      exit 1
    fi
    log_info "Falling back to GITHUB_TOKEN (PAT) for cleanup"
  }
  # Export so all helper functions (github_delete_team etc.) pick it up via
  # the ${GITHUB_TOKEN:-...} pattern without re-reading from test.env.
  GITHUB_TOKEN="$token"

  local dry=${E2E_DRY_RUN:-false}
  local do_repos=${E2E_CLEANUP_REPOS:-true}
  local repo_prefix=${E2E_REPO_PREFIX:-e2e}
  section_begin "GitHub cleanup for org=${org}"
  log_step "dryRun=${dry}, repos=${do_repos}, repoPrefix=${repo_prefix}"

  # Resolve team names from env
  local TEAM_1 TEAM_2 OWNER_TEAM LDAP_TEAM HTTP_TEAM STATIC_TEAM EMAIL_TEAM
  TEAM_1=$(read_env_var TEAM_1)
  TEAM_2=$(read_env_var TEAM_2)
  OWNER_TEAM=$(read_env_var ORGANIZATION_OWNER_TEAM)
  LDAP_TEAM=$(read_env_var LDAP_GROUP_PROVIDER_TEAM_NAME)
  HTTP_TEAM=$(read_env_var EMP_HTTP_TEAM_NAME)
  STATIC_TEAM=$(read_env_var EMP_STATIC_TEAM_NAME)
  EMAIL_TEAM=$(read_env_var EMAIL_DOMAIN_TEST_TEAM_NAME)

  # Fetch teams once
  local code
  code=$(github_fetch_teams_json)
  if [[ "$code" != "200" ]]; then
    echo "ERROR: Failed to fetch teams for cleanup: HTTP ${code}" >&2
    cat /tmp/teams.json >&2 || true
    exit 1
  fi

  # Build candidate list and delete
  local -a candidates
  for t in "$TEAM_1" "$TEAM_2" "$OWNER_TEAM" "$LDAP_TEAM" "$HTTP_TEAM" "$STATIC_TEAM" "$EMAIL_TEAM"; do
    [[ -z "$t" ]] && continue
    candidates+=("$t")
  done

  if ((${#candidates[@]} == 0)); then
    echo "[$(ts)] INFO: No team names found in env; nothing to delete."
  else
    echo "[$(ts)] INFO: Candidate teams to delete: ${candidates[*]}"
  fi

  local deleted_any=false
  for name in "${candidates[@]}"; do
    local slug
    slug=$(github_find_team "$name")
    if [[ -z "$slug" || "$slug" == "null" ]]; then
      echo "[$(ts)] INFO: Team not found (skip): ${name}"
      continue
    fi
    if [[ "$dry" == "true" ]]; then
      echo "[$(ts)] INFO: DRY-RUN would delete team: ${slug}"
      continue
    fi
    local dcode
    dcode=$(github_delete_team "$slug")
    if [[ "$dcode" == "204" || "$dcode" == "200" ]]; then
      echo "[$(ts)] INFO: Deleted team: ${slug}"
      deleted_any=true
    else
      echo "[$(ts)] ERROR: Failed to delete team ${slug} (HTTP ${dcode})" >&2
      if [[ -s /tmp/delteam.json ]]; then
        local err_line
        err_line=$(jq -r '"message: \(.message // "N/A"), status: \(.status // "N/A"), doc: \(.documentation_url // "N/A")"' /tmp/delteam.json 2>/dev/null)
        if [[ -n "$err_line" && "$err_line" != "message: N/A, status: N/A, doc: N/A" ]]; then
          echo "Details: ${err_line}" >&2
        fi
      fi
      exit 1
    fi
  done

  # Optionally delete teams matching a prefix (e.g. leftover controller-test tm- teams)
  local team_prefixes=${E2E_CLEANUP_TEAM_PREFIXES:-}
  if [[ -n "$team_prefixes" ]]; then
    IFS=',' read -ra prefix_list <<< "$team_prefixes"
    for prefix in "${prefix_list[@]}"; do
      [[ -z "$prefix" ]] && continue
      local prefix_teams
      prefix_teams=$(jq -r --arg p "$prefix" '.[] | select(.slug | startswith($p)) | .slug' /tmp/teams.json)
      if [[ -z "$prefix_teams" ]]; then
        echo "[$(ts)] INFO: No teams found with prefix '${prefix}'."
        continue
      fi
      echo "[$(ts)] INFO: Teams to delete with prefix '${prefix}':"
      echo "$prefix_teams" | sed 's/^/  - /'
      while IFS= read -r slug; do
        [[ -z "$slug" ]] && continue
        if [[ "$dry" == "true" ]]; then
          echo "[$(ts)] INFO: DRY-RUN would delete team: ${slug}"
          continue
        fi
        local pcode
        pcode=$(github_delete_team "$slug")
        if [[ "$pcode" == "204" || "$pcode" == "200" ]]; then
          echo "[$(ts)] INFO: Deleted team: ${slug}"
          deleted_any=true
        else
          echo "[$(ts)] WARN: Failed to delete team ${slug} (HTTP ${pcode}); continuing" >&2
        fi
      done <<< "$prefix_teams"
    done
  fi

  # Optionally delete repositories by prefix
  if [[ "$do_repos" == "true" ]]; then
    if [[ -z "$repo_prefix" ]]; then
      echo "[$(ts)] WARN: E2E_CLEANUP_REPOS=true but E2E_REPO_PREFIX is empty; skipping repo deletion for safety." >&2
    else
      local rcode
      rcode=$(github_list_repos_json)
      if [[ "$rcode" != "200" ]]; then
        echo "[$(ts)] ERROR: Failed to list repos (HTTP ${rcode})" >&2
        cat /tmp/repos.json >&2 || true
        exit 1
      fi
      local repos
      repos=$(jq -r --arg p "$repo_prefix" '.[] | select(.name | startswith($p)) | .name' /tmp/repos.json)
      if [[ -z "$repos" ]]; then
        echo "[$(ts)] INFO: No repositories found with prefix '${repo_prefix}'."
      else
        echo "[$(ts)] INFO: Repositories matching prefix '${repo_prefix}':"
        echo "$repos" | sed 's/^/  - /'
        while IFS= read -r repo; do
          [[ -z "$repo" ]] && continue
          if [[ "$dry" == "true" ]]; then
            echo "[$(ts)] INFO: DRY-RUN would delete repo: ${org}/${repo}"
            continue
          fi
          local delrc
          delrc=$(github_delete_repo "$repo")
          if [[ "$delrc" == "204" || "$delrc" == "200" ]]; then
            echo "[$(ts)] INFO: Deleted repo: ${org}/${repo}"
          else
            echo "[$(ts)] ERROR: Failed to delete repo ${org}/${repo} (HTTP ${delrc})" >&2
            cat /tmp/delrepo.json >&2 || true
            exit 1
          fi
        done <<< "$repos"
      fi
    fi
  fi

  # Optionally delete repositories matching extra prefixes (e.g. controller-test repo-priv-/repo-pub-).
  # Works independently of E2E_CLEANUP_REPOS — set E2E_CLEANUP_REPO_PREFIXES to a comma-separated list.
  local repo_prefixes=${E2E_CLEANUP_REPO_PREFIXES:-}
  if [[ -n "$repo_prefixes" ]]; then
    local rcode2
    rcode2=$(github_list_repos_json)
    if [[ "$rcode2" != "200" ]]; then
      echo "[$(ts)] ERROR: Failed to list repos for prefix cleanup (HTTP ${rcode2})" >&2
    else
      IFS=',' read -ra rprefix_list <<< "$repo_prefixes"
      for rprefix in "${rprefix_list[@]}"; do
        [[ -z "$rprefix" ]] && continue
        local prefix_repos
        prefix_repos=$(jq -r --arg p "$rprefix" '.[] | select(.name | startswith($p)) | .name' /tmp/repos.json)
        if [[ -z "$prefix_repos" ]]; then
          echo "[$(ts)] INFO: No repos found with prefix '${rprefix}'."
          continue
        fi
        echo "[$(ts)] INFO: Repos to delete with prefix '${rprefix}':"
        echo "$prefix_repos" | sed 's/^/  - /'
        while IFS= read -r repo; do
          [[ -z "$repo" ]] && continue
          if [[ "$dry" == "true" ]]; then
            echo "[$(ts)] INFO: DRY-RUN would delete repo: ${org}/${repo}"
            continue
          fi
          local delrc2
          delrc2=$(github_delete_repo "$repo")
          if [[ "$delrc2" == "204" || "$delrc2" == "200" ]]; then
            echo "[$(ts)] INFO: Deleted repo: ${org}/${repo}"
          else
            echo "[$(ts)] ERROR: Failed to delete repo ${org}/${repo} (HTTP ${delrc2})" >&2
            cat /tmp/delrepo.json >&2 || true
          fi
        done <<< "$prefix_repos"
      done
    fi
  fi

    # Revert organization owners to only ORGANIZATION_OWNER_USER
    local OWNER_GH_USER
    OWNER_GH_USER=$(read_env_var ORGANIZATION_OWNER_USER)
    if [[ -n "$OWNER_GH_USER" ]]; then
      log_step "Reverting organization owners to only: ${OWNER_GH_USER}"
      local acode
      acode=$(github_list_org_admins)
      if [[ "$acode" != "200" ]]; then
        echo "[$(ts)] ERROR: Failed to list org admins (HTTP ${acode})" >&2
        cat /tmp/admins.json >&2 || true
        exit 1
      fi
      # Ensure desired owner is admin
      if jq -e --arg u "$OWNER_GH_USER" '.[] | select(.login==$u)' /tmp/admins.json >/dev/null 2>&1; then
        if e2e_verbose_true; then log_observe "Owner already admin: ${OWNER_GH_USER}"; fi
      else
        if [[ "$dry" == "true" ]]; then
          echo "[$(ts)] INFO: DRY-RUN would promote ${OWNER_GH_USER} to org admin"
        else
          local pcode
          pcode=$(github_set_org_membership_role "$OWNER_GH_USER" "admin")
          if [[ "$pcode" != "200" && "$pcode" != "201" ]]; then
            echo "[$(ts)] ERROR: Failed to set admin for ${OWNER_GH_USER} (HTTP ${pcode})" >&2
            cat "/tmp/membership_${OWNER_GH_USER}.json" >&2 || true
            exit 1
          else
            echo "[$(ts)] INFO: Ensured ${OWNER_GH_USER} is org admin (HTTP ${pcode})"
          fi
        fi
        # Refresh admins list after potential change
        acode=$(github_list_org_admins)
        [[ "$acode" == "200" ]] || true
      fi
      # Demote all other admins
      if [[ -s /tmp/admins.json ]]; then
        local others
        others=$(jq -r --arg u "$OWNER_GH_USER" '.[] | select(.login!=$u) | .login' /tmp/admins.json)
        if [[ -z "$others" ]]; then
          if e2e_verbose_true; then log_observe "No other admins to demote"; fi
        else
          while IFS= read -r adm; do
            [[ -z "$adm" ]] && continue
            if [[ "$dry" == "true" ]]; then
              echo "[$(ts)] INFO: DRY-RUN would demote admin to member: ${adm}"
              continue
            fi
            local dcode
            dcode=$(github_set_org_membership_role "$adm" "member")
            if [[ "$dcode" != "200" && "$dcode" != "201" ]]; then
              echo "[$(ts)] ERROR: Failed to demote ${adm} to member (HTTP ${dcode})" >&2
              cat "/tmp/membership_${adm}.json" >&2 || true
              exit 1
            else
              echo "[$(ts)] INFO: Demoted admin to member: ${adm}"
            fi
          done <<< "$others"
        fi
      fi
    else
      log_info "ORGANIZATION_OWNER_USER not set; skipping owners revert"
    fi

  echo "[$(ts)] STEP: GitHub cleanup finished (dryRun=${dry})"
}

# ------------------------------
# Ruleset scenario
# ------------------------------
# Applies a GithubOrganizationRuleset CR targeting a freshly-created repository
# and verifies the rule is visible on that repository via the GitHub API.
# In mock mode the API call to verify the repo-level ruleset is skipped because
# the mock server does not implement GET /repos/{org}/{repo}/rulesets.
run_ruleset_scenario() {
  ensure_jq
  local ORG GITHUB_NAME NS
  ORG=$(read_env_var ORGANIZATION)
  NS="${NAMESPACE}"
  GITHUB_NAME=$(get_github_name "${NS}")

  if [[ -z "$GITHUB_NAME" ]]; then
    log_info "Ruleset scenario skipped: no Github CR found in ${NS}"
    return 0
  fi

  # Derive a unique suffix so parallel/repeated runs don't collide.
  local SUFFIX
  SUFFIX=$(tr -dc 'a-f0-9' < /dev/urandom 2>/dev/null | head -c 8 || date +%s | tail -c 8)
  local REPO_NAME="e2e-rs-${SUFFIX}"
  local RS_NAME="e2e-ruleset-${SUFFIX}"
  local RS_GITHUB_NAME="e2e-ruleset-gh-${SUFFIX}"

  section_begin "Ruleset scenario (repo=${REPO_NAME})"

  # Obtain a short-lived GitHub App token (or fall back to mock token).
  local TOKEN="${GITHUB_TOKEN:-}"
  if [[ -z "$TOKEN" ]]; then
    TOKEN=$(github_get_installation_token 2>/dev/null) || TOKEN=""
  fi
  if [[ -z "$TOKEN" ]]; then
    log_info "Ruleset scenario skipped: could not obtain GitHub token"
    return 0
  fi
  GITHUB_TOKEN="$TOKEN"

  # Create a private repo scoped to this run.
  log_step "Creating repo ${ORG}/${REPO_NAME}"
  local code
  code=$(github_create_repo "${REPO_NAME}" "true")
  if [[ "$code" != "201" && "$code" != "200" ]]; then
    log_info "Ruleset scenario: failed to create repo (HTTP ${code}); skipping"
    return 0
  fi

  # Delete the repo on exit regardless of outcome.
  local _rs_cleanup_repo="${REPO_NAME}"
  local _rs_cleanup_org="${ORG}"
  local _rs_cleanup_token="${GITHUB_TOKEN}"
  local _rs_cleanup_api="${GITHUB_API:-$(read_env_var GITHUB_V3_API_URL)}"
  # shellcheck disable=SC2064
  trap "
    curl -sS -o /dev/null -w '' -X DELETE \
      -H 'Authorization: token ${_rs_cleanup_token}' \
      -H 'Accept: application/vnd.github+json' \
      '${_rs_cleanup_api}/repos/${_rs_cleanup_org}/${_rs_cleanup_repo}' || true
  " RETURN

  # Apply the GithubOrganizationRuleset CR.
  log_step "Applying GithubOrganizationRuleset ${RS_NAME} in ${NS}"
  kubectl -n "${NS}" apply -f - <<EOF
apiVersion: repo-guard.cloudoperators.dev/v1
kind: GithubOrganizationRuleset
metadata:
  name: ${RS_NAME}
  labels:
    repo-guard.cloudoperators.dev/addRuleset: "true"
    repo-guard.cloudoperators.dev/removeRuleset: "true"
spec:
  github: ${GITHUB_NAME}
  organization: ${ORG}
  name: ${RS_GITHUB_NAME}
  target: branch
  enforcement: active
  conditions:
    refName:
      include: ["~DEFAULT_BRANCH"]
    repositoryName:
      include: ["${REPO_NAME}"]
  rules:
    nonFastForward: true
EOF

  # Wait for the CR to reach Ready state and capture the rulesetId.
  log_step "Waiting for GithubOrganizationRuleset/${RS_NAME} to be Ready"
  local timeout_sec=${E2E_TIMEOUT:-180}
  local interval=${E2E_INTERVAL:-3}
  local start; start=$(date +%s)
  local RULESET_ID=""
  while true; do
    local state
    state=$(kubectl -n "${NS}" get githuborganizationruleset "${RS_NAME}" \
      -o jsonpath='{.status.state}' 2>/dev/null || true)
    RULESET_ID=$(kubectl -n "${NS}" get githuborganizationruleset "${RS_NAME}" \
      -o jsonpath='{.status.rulesetId}' 2>/dev/null || true)
    if [[ "$state" == "Ready" && -n "$RULESET_ID" ]]; then break; fi
    # Detect plan-level 403 and skip gracefully instead of timing out.
    if [[ "$state" == "Failed" ]]; then
      local msg
      msg=$(kubectl -n "${NS}" get githuborganizationruleset "${RS_NAME}" \
        -o jsonpath='{.status.message}' 2>/dev/null || true)
      if [[ "$msg" == *"403"* && "$msg" == *"Upgrade to GitHub"* ]]; then
        log_info "Ruleset scenario skipped: org does not support rulesets (requires GitHub Team/Enterprise plan)"
        kubectl -n "${NS}" delete githuborganizationruleset "${RS_NAME}" --ignore-not-found >/dev/null 2>&1 || true
        return 0
      fi
    fi
    local now; now=$(date +%s)
    if (( now - start >= timeout_sec )); then
      echo "[$(ts)] ERROR: Timeout waiting for GithubOrganizationRuleset/${RS_NAME} to be Ready (last state=${state})" >&2
      kubectl -n "${NS}" get githuborganizationruleset "${RS_NAME}" -o json >&2 || true
      kubectl -n "${NS}" delete githuborganizationruleset "${RS_NAME}" --ignore-not-found >/dev/null 2>&1 || true
      return 1
    fi
    sleep "$interval"
  done
  log_observe "GithubOrganizationRuleset/${RS_NAME} Ready, rulesetId=${RULESET_ID}"

  # In live mode: verify the ruleset is visible on the targeted repo via GitHub API.
  if [[ "${USE_MOCK_GITHUB}" != "true" ]]; then
    log_step "Verifying ruleset ${RULESET_ID} is applied to repo ${REPO_NAME} on GitHub"
    local found=false
    start=$(date +%s)
    while true; do
      local repo_rulesets_code
      repo_rulesets_code=$(curl -sS \
        -o /tmp/repo-rulesets.json \
        -w "%{http_code}" \
        -H "Authorization: token ${GITHUB_TOKEN}" \
        -H "Accept: application/vnd.github+json" \
        "${_rs_cleanup_api}/repos/${ORG}/${REPO_NAME}/rulesets")
      if [[ "$repo_rulesets_code" == "200" ]]; then
        if jq -e --argjson id "${RULESET_ID}" '.[] | select(.id == $id)' /tmp/repo-rulesets.json >/dev/null 2>&1; then
          found=true
          break
        fi
      fi
      local now; now=$(date +%s)
      if (( now - start >= timeout_sec )); then
        echo "[$(ts)] ERROR: Ruleset ${RULESET_ID} not found on repo ${REPO_NAME} after ${timeout_sec}s" >&2
        cat /tmp/repo-rulesets.json >&2 || true
        kubectl -n "${NS}" delete githuborganizationruleset "${RS_NAME}" --ignore-not-found >/dev/null 2>&1 || true
        return 1
      fi
      sleep "$interval"
    done
    if [[ "$found" == "true" ]]; then
      log_observe "Ruleset ${RULESET_ID} confirmed on repo ${REPO_NAME} ✓"
    fi
  else
    log_info "Mock mode: skipping repo-level ruleset verification (mock server does not implement GET /repos/{org}/{repo}/rulesets)"
  fi

  # Delete the CR and wait for finalizer cleanup.
  log_step "Deleting GithubOrganizationRuleset/${RS_NAME}"
  kubectl -n "${NS}" delete githuborganizationruleset "${RS_NAME}" --ignore-not-found >/dev/null
  start=$(date +%s)
  while kubectl -n "${NS}" get githuborganizationruleset "${RS_NAME}" >/dev/null 2>&1; do
    local now; now=$(date +%s)
    if (( now - start >= timeout_sec )); then
      echo "[$(ts)] WARN: GithubOrganizationRuleset/${RS_NAME} finalizer did not clear within ${timeout_sec}s" >&2
      break
    fi
    sleep "$interval"
  done

  log_observe "Ruleset scenario completed ✓"
}

# ------------------------------
# Repository selector scenario (dry run)
# ------------------------------
# Applies a dryRun GithubOrganizationRuleset with a repositorySelector and checks
# the full fact-based flow without writing to GitHub:
#   scanner creates the org's GithubOrgRepositoryScan and GithubOrgRepository CRs
#   -> the ruleset waits (WaitingForRepositoryFacts) until a pass completes
#   -> the growth ratchet (maxExclusionGrowthPercent: 0) refuses new exclusions
#   -> the force label accepts them; Ready=True/DryRun with the selection in status
#   -> no ruleset is created on GitHub; deleting the CR removes the scan.
# Requires the repository fact scanner (always on in mock mode; in live mode
# only when REPO_SCANNER_GITHUB_* credentials are in test.env).
run_selector_dryrun_scenario() {
  ensure_jq
  local NS="${NAMESPACE}" ORG GITHUB_NAME
  ORG=$(read_env_var ORGANIZATION)
  GITHUB_NAME=$(get_github_name "${NS}")
  if ! kubectl -n "${NS}" get deploy -o json | jq -e '[.items[].spec.template.spec.containers[].args[]?] | index("--repo-scanner-enabled")' >/dev/null; then
    log_info "Repository selector scenario skipped: repository fact scanner is not enabled"
    return 0
  fi

  local SUFFIX RS_NAME RS_GITHUB_NAME
  SUFFIX=$(tr -dc 'a-f0-9' < /dev/urandom 2>/dev/null | head -c 8 || date +%s | tail -c 8)
  RS_NAME="e2e-selector-${SUFFIX}"
  RS_GITHUB_NAME="e2e-selector-gh-${SUFFIX}"
  local timeout_sec=${E2E_SELECTOR_TIMEOUT:-300} interval=${E2E_INTERVAL:-3}

  section_begin "Repository selector scenario, dry run (ruleset=${RS_NAME})"
  # shellcheck disable=SC2064
  trap "kubectl -n '${NS}' delete githuborganizationruleset '${RS_NAME}' --ignore-not-found >/dev/null 2>&1 || true" RETURN

  log_step "Applying dryRun GithubOrganizationRuleset ${RS_NAME} with repositorySelector"
  kubectl -n "${NS}" apply -f - <<YAML
apiVersion: repo-guard.cloudoperators.dev/v1
kind: GithubOrganizationRuleset
metadata:
  name: ${RS_NAME}
  labels:
    repo-guard.cloudoperators.dev/dryRun: "true"
    repo-guard.cloudoperators.dev/removeRuleset: "false"
spec:
  github: ${GITHUB_NAME}
  organization: ${ORG}
  name: ${RS_GITHUB_NAME}
  target: branch
  enforcement: evaluate
  conditions:
    refName:
      include: ["~DEFAULT_BRANCH"]
  repositorySelector:
    match:
      allOf:
        - predicate: is_code
        - not: { predicate: archived }
    maxExclusionGrowthPercent: 0
  rules:
    nonFastForward: true
YAML

  rs_field() {
    kubectl -n "${NS}" get githuborganizationruleset "${RS_NAME}" -o json 2>/dev/null | jq -r "$1 // empty"
  }
  rs_reason() { rs_field '.status.conditions[]? | select(.type=="Ready") | .reason'; }

  log_expect "the selection is evaluated once the first scan pass completes"
  local start reason seen_waiting=false
  start=$(date +%s)
  while true; do
    reason=$(rs_reason)
    [[ "$reason" == "WaitingForRepositoryFacts" ]] && seen_waiting=true
    if [[ "$reason" == "ExclusionGuardBlocked" || "$reason" == "DryRun" ]]; then break; fi
    if (( $(date +%s) - start >= timeout_sec )); then
      echo "[$(ts)] ERROR: ${RS_NAME} did not evaluate its selector within ${timeout_sec}s (reason=${reason})" >&2
      kubectl -n "${NS}" get githuborganizationruleset "${RS_NAME}" -o yaml >&2 || true
      kubectl -n "${NS}" get githuborgrepositoryscans -o yaml >&2 || true
      return 1
    fi
    sleep "$interval"
  done
  log_observe "reason=${reason} (saw WaitingForRepositoryFacts first: ${seen_waiting})"

  local scan_json scan_gen scan_repos repo_crs
  scan_json=$(kubectl -n "${NS}" get githuborgrepositoryscans -o json | jq --arg g "${GITHUB_NAME}" --arg o "${ORG}" \
    '[.items[] | select(.spec.github == $g and .spec.organization == $o)][0]')
  scan_gen=$(jq -r '.status.scanGeneration // 0' <<<"${scan_json}")
  scan_repos=$(jq -r '.status.repositories // 0' <<<"${scan_json}")
  repo_crs=$(kubectl -n "${NS}" get githuborgrepositories -o json | jq --arg o "${ORG}" '[.items[] | select(.spec.organization == $o)] | length')
  if (( scan_gen < 1 )) || [[ "${repo_crs}" != "${scan_repos}" ]]; then
    echo "[$(ts)] ERROR: scan not complete or GithubOrgRepository count mismatch (scanGeneration=${scan_gen}, repositories=${scan_repos}, CRs=${repo_crs})" >&2
    return 1
  fi
  log_observe "GithubOrgRepositoryScan scanGeneration=${scan_gen}, ${repo_crs} GithubOrgRepository CRs"

  if [[ "$reason" == "ExclusionGuardBlocked" ]]; then
    log_observe "ratchet refused: $(rs_field '.status.message')"
    log_step "Setting forceRepositorySelection=true to accept the selection"
    kubectl -n "${NS}" label githuborganizationruleset "${RS_NAME}" repo-guard.cloudoperators.dev/forceRepositorySelection=true --overwrite >/dev/null
    start=$(date +%s)
    until [[ "$(rs_reason)" == "DryRun" ]]; do
      if (( $(date +%s) - start >= timeout_sec )); then
        echo "[$(ts)] ERROR: ${RS_NAME} did not reach DryRun after forcing (reason=$(rs_reason))" >&2
        kubectl -n "${NS}" get githuborganizationruleset "${RS_NAME}" -o yaml >&2 || true
        return 1
      fi
      sleep "$interval"
    done
  elif [[ "${USE_MOCK_GITHUB}" == "true" ]]; then
    echo "[$(ts)] ERROR: expected the growth ratchet to refuse the first selection (mock repositories are not code)" >&2
    return 1
  fi

  local excluded undetermined ruleset_id
  excluded=$(rs_field '.status.repositorySelection.excludedRepositories | length')
  undetermined=$(rs_field '.status.repositorySelection.undetermined')
  ruleset_id=$(rs_field '.status.rulesetId')
  log_observe "Ready/DryRun: $(rs_field '.status.message')"
  if [[ "$(rs_field '.status.state')" != "Ready" || -n "${ruleset_id}" ]]; then
    echo "[$(ts)] ERROR: expected state Ready and no rulesetId in dry run (state=$(rs_field '.status.state'), rulesetId=${ruleset_id})" >&2
    return 1
  fi
  if [[ "${USE_MOCK_GITHUB}" == "true" && "${excluded:-0}" != "$(( scan_repos - ${undetermined:-0} ))" ]]; then
    echo "[$(ts)] ERROR: expected every scanned mock repository to be excluded (excluded=${excluded}, repositories=${scan_repos}, undetermined=${undetermined})" >&2
    return 1
  fi

  if [[ -n "${GITHUB_TOKEN:-}" && -n "${GITHUB_API:-}" ]]; then
    log_step "Verifying no ruleset named ${RS_GITHUB_NAME} exists on GitHub"
    if curl -sS -H "Authorization: token ${GITHUB_TOKEN}" -H "Accept: application/vnd.github+json" \
        "${GITHUB_API}/orgs/${ORG}/rulesets?per_page=100" | jq -e --arg n "${RS_GITHUB_NAME}" '.[]? | select(.name == $n)' >/dev/null; then
      echo "[$(ts)] ERROR: dry run created ruleset ${RS_GITHUB_NAME} on GitHub" >&2
      return 1
    fi
    log_observe "no GitHub ruleset created ✓"
  fi

  log_step "Deleting ${RS_NAME}; the scan is removed once no selector ruleset references the org"
  kubectl -n "${NS}" delete githuborganizationruleset "${RS_NAME}" --ignore-not-found >/dev/null
  local others
  others=$(kubectl -n "${NS}" get githuborganizationrulesets -o json | jq '[.items[] | select(.spec.repositorySelector != null)] | length')
  if [[ "${others}" == "0" ]]; then
    start=$(date +%s)
    while [[ -n "$(kubectl -n "${NS}" get githuborgrepositoryscans -o name 2>/dev/null)" ]]; do
      if (( $(date +%s) - start >= timeout_sec )); then
        echo "[$(ts)] ERROR: GithubOrgRepositoryScan was not removed after the last selector ruleset was deleted" >&2
        return 1
      fi
      sleep "$interval"
    done
    log_observe "GithubOrgRepositoryScan removed ✓"
  fi
  section_end
}

# ------------------------------
# Teams scenario (Greenhouse-driven)
# ------------------------------

ensure_jq() {
  if ! command -v jq >/dev/null 2>&1; then
    echo "ERROR: jq is required for teams scenario. Please install jq and retry." >&2
    exit 1
  fi
}

# ------------------------------
# Logging helpers
# ------------------------------

ts() {
  date '+%Y-%m-%d %H:%M:%S'
}

e2e_verbose_true() {
  local v=${E2E_VERBOSE:-true}
  [[ "$v" == "true" || "$v" == "1" || "$v" == "yes" ]]
}

log_step() {
  echo "[$(ts)] STEP: $*"
}

log_info() {
  echo "[$(ts)] INFO: $*"
}

log_expect() {
  echo "[$(ts)] EXPECT: $*"
}

log_observe() {
  echo "[$(ts)] OBSERVED: $*"
}

# Patch a transient trigger label on a GithubTeam to nudge a reconcile
# Usage: bump_trigger_label <githubteam-name> [namespace]
bump_trigger_label() {
  local gt_name=$1
  local ns=${2:-${NAMESPACE}}
  local ts_val
  ts_val=$(date +%s)
  if command -v jq >/dev/null 2>&1; then
    local patch
    patch=$(jq -nc --arg k "${E2E_TRIGGER_LABEL_KEY}" --arg v "${ts_val}" '{metadata:{labels:{($k):$v}}}')
    echo "[$(ts)] TRIGGER: Patching label ${E2E_TRIGGER_LABEL_KEY}=${ts_val} on GithubTeam/${gt_name} in ${ns}"
    kubectl -n "${ns}" patch githubteam "${gt_name}" --type=merge -p "${patch}" >/dev/null 2>&1 || true
  else
    # Fallback without jq; try simple JSON with the default key
    echo "[$(ts)] TRIGGER: Patching label ${E2E_TRIGGER_LABEL_KEY}=${ts_val} on GithubTeam/${gt_name} in ${ns} (no jq)"
    kubectl -n "${ns}" patch githubteam "${gt_name}" --type=merge -p "{\"metadata\":{\"labels\":{\"${E2E_TRIGGER_LABEL_KEY}\":\"${ts_val}\"}}}" >/dev/null 2>&1 || true
  fi
}

get_github_name() {
  local ns=${1:-${NAMESPACE}}
  kubectl -n "${ns}" get github -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true
}

apply_greenhouse_team() {
  local name=$1
  local ns=${2:-${NAMESPACE}}
  kubectl -n "${ns}" apply -f - <<EOF
apiVersion: greenhouse.sap/v1alpha1
kind: Team
metadata:
  name: ${name}
spec:
  description: E2E team ${name}
EOF
}

# Patch Greenhouse Team .status.members to the provided comma-separated list of IDs
patch_greenhouse_team_members() {
  local team_name=$1; shift
  local ids_csv=$1
  local ns=${2:-${NAMESPACE}}
  local json_members
  if [[ -z "$ids_csv" ]]; then
    json_members="[]"
  else
    # build JSON array of objects {"id":"<id>", "email":"<id>@example.com", "firstName":"<id>", "lastName":"<id>"}
    json_members=$(printf '%s' "$ids_csv" | awk -F, '{
      printf "[";
      for(i=1;i<=NF;i++){
        gsub(/^\"|\"$/,"",$i); gsub(/^\s+|\s+$/,"",$i);
        printf (i>1?",":"") "{\"id\":\"" $i "\",\"email\":\"" $i "@example.com\",\"firstName\":\"" $i "\",\"lastName\":\"" $i "\"}"
      }
      printf "]";
    }')
  fi
  log_step "Patching Greenhouse Team status: team=${team_name} members=${ids_csv} in ${ns}"
  kubectl -n "${ns}" patch team "${team_name}" --type=merge --subresource=status -p "{\"status\":{\"members\":${json_members}, \"statusConditions\": {\"conditions\": []}}}"
}

mk_gt_name() {
  local github_name=$1 org=$2 team=$3
  # Match Helm template transformations:
  # name: {{ $githubKey }}--{{ $org.organization | replace "/" "-" | lower }}--{{ $team.name | replace "_" "-" | replace " " "-" | lower }}
  local org_sanitized=${org//\//-}
  local team_sanitized=${team//_/ -}
  team_sanitized=${team_sanitized// /-}
  # Lowercase
  org_sanitized=$(echo -n "$org_sanitized" | tr '[:upper:]' '[:lower:]')
  team_sanitized=$(echo -n "$team_sanitized" | tr '[:upper:]' '[:lower:]')
  echo -n "${github_name}--${org_sanitized}--${team_sanitized}"
}

wait_for_resource() {
  local kind=$1 name=$2
  local ns=${3:-${NAMESPACE}}
  local timeout_sec=${E2E_TIMEOUT:-180}
  local interval=${E2E_INTERVAL:-3}
  local start=$(date +%s)
  while true; do
    if kubectl -n "${ns}" get "$kind" "$name" >/dev/null 2>&1; then
      return 0
    fi
    local now=$(date +%s)
    if (( now - start >= timeout_sec )); then
      echo "Timeout waiting for ${kind}/${name} to exist" >&2
      return 1
    fi
    sleep "$interval"
  done
}

# ------------------------------
# Readiness waits and GitHub API helpers
# ------------------------------

wait_for_controller_readiness() {
  local ns=${1:-${NAMESPACE}}
  local timeout_sec=${E2E_TIMEOUT:-180}
  local interval=${E2E_INTERVAL:-3}
  local start=$(date +%s)
  log_step "Waiting for Github.status.state == running in ${ns}"
  while true; do
    local state
    state=$(kubectl -n "${ns}" get github -o json 2>/dev/null | jq -r '.items[0].status.state // ""') || true
    if [[ "$state" == "running" ]]; then break; fi
    local now=$(date +%s)
    if (( now - start >= timeout_sec )); then
      echo "[$(ts)] ERROR: Timeout waiting for Github to be running in ${ns} (last state=${state})" >&2
      kubectl -n "${ns}" get github -o json | jq '.' >&2 || true
      exit 1
    fi
    if e2e_verbose_true; then log_observe "Github.status.state=${state:-<empty>} (waiting)"; fi
    sleep "$interval"
  done
  log_info "Github.status.state is running in ${ns}"

  log_step "Waiting for GithubOrganization to converge in ${ns} (status=Complete OR operations queue empty)"
  start=$(date +%s)
  while true; do
    local orgjson
    orgjson=$(kubectl -n "${ns}" get githuborganization -o json 2>/dev/null) || true
    if [[ -n "$orgjson" ]] && echo "$orgjson" | jq -e '.items | length > 0' >/dev/null; then
      local status ops
      status=$(echo "$orgjson" | jq -r '.items[0].status.orgStatus // ""')
      ops=$(echo "$orgjson" | jq -r '.items[0].status.operations | length // 0')
      if [[ "$status" =~ ^[Cc]omplete$ || "$ops" == "0" ]]; then
        break
      fi
      if e2e_verbose_true; then log_observe "GithubOrganization.orgStatus=${status:-<empty>} operations=${ops} (waiting)"; fi
    fi
    local now=$(date +%s)
    if (( now - start >= timeout_sec )); then
      echo "[$(ts)] ERROR: Timeout waiting for GithubOrganization to converge in ${ns}" >&2
      echo "$orgjson" | jq '.' >&2 || true
      exit 1
    fi
    sleep "$interval"
  done
  log_info "GithubOrganization convergence reached in ${ns}"
}

github_fetch_teams_json() {
  local api="${GITHUB_API:-$(read_env_var GITHUB_V3_API_URL)}"
  local org=$(read_env_var ORGANIZATION)
  local token="${GITHUB_TOKEN:-$(read_env_var GITHUB_TOKEN)}"
  local page=1 all="[]" batch code
  while true; do
    code=$(curl -sS -o /tmp/teams_page.json -w "%{http_code}" \
      -H "Authorization: token ${token}" -H "Accept: application/vnd.github+json" \
      "${api}/orgs/${org}/teams?per_page=100&page=${page}")
    if [[ "$code" != "200" ]]; then
      echo "$code"
      return
    fi
    batch=$(cat /tmp/teams_page.json)
    if [[ "$(echo "$batch" | jq 'length')" -eq 0 ]]; then
      break
    fi
    all=$(echo "$all $batch" | jq -s '.[0] + .[1]')
    page=$((page + 1))
  done
  echo "$all" > /tmp/teams.json
  echo "200"
}

github_find_team() {
  local name=$1
  jq -r --arg n "$name" '[.[] | select((.slug==$n) or (.name==$n))][0].slug' /tmp/teams.json
}

github_check_team_member() {
  local team_slug=$1
  local username=$2
  local api="${GITHUB_API:-$(read_env_var GITHUB_V3_API_URL)}"
  local org=$(read_env_var ORGANIZATION)
  local token="${GITHUB_TOKEN:-$(read_env_var GITHUB_TOKEN)}"
  curl -sS -o /tmp/tm.json -w "%{http_code}" \
    -H "Authorization: token ${token}" -H "Accept: application/vnd.github+json" \
    "${api}/orgs/${org}/teams/${team_slug}/memberships/${username}"
}

github_list_org_admins() {
  local api="${GITHUB_API:-$(read_env_var GITHUB_V3_API_URL)}"
  local org=$(read_env_var ORGANIZATION)
  local token="${GITHUB_TOKEN:-$(read_env_var GITHUB_TOKEN)}"
  curl -sS -o /tmp/admins.json -w "%{http_code}" \
    -H "Authorization: token ${token}" -H "Accept: application/vnd.github+json" \
    "${api}/orgs/${org}/members?role=admin&per_page=100"
}

# Set GitHub organization membership role for a user (admin|member)
# Writes response body to /tmp/membership_<username>.json and prints HTTP status code
github_set_org_membership_role() {
  local username=$1
  local role=$2

  if [[ -z "$username" || -z "$role" ]]; then
    echo "[$(ts)] ERROR: github_set_org_membership_role requires <username> and <role> (admin|member)" >&2
    echo "0"
    return 1
  fi

  if [[ "$role" != "admin" && "$role" != "member" ]]; then
    echo "[$(ts)] ERROR: Invalid role '$role'. Must be 'admin' or 'member'." >&2
    echo "0"
    return 1
  fi

  local api="${GITHUB_API:-$(read_env_var GITHUB_V3_API_URL)}"
  local org=$(read_env_var ORGANIZATION)
  local token="${GITHUB_TOKEN:-$(read_env_var GITHUB_TOKEN)}"

  curl -sS -o "/tmp/membership_${username}.json" -w "%{http_code}" \
    -X PUT \
    -H "Authorization: token ${token}" \
    -H "Accept: application/vnd.github+json" \
    -H "Content-Type: application/json" \
    -d "{\"role\":\"${role}\"}" \
    "${api}/orgs/${org}/memberships/${username}"
}

# Return the first GithubOrganization resource name in the namespace
get_org_resource_name() {
  local ns=${1:-${NAMESPACE}}
  kubectl -n "${ns}" get githuborganization -o json 2>/dev/null | jq -r '.items[0].metadata.name // empty' || true
}

# Ensure the GithubOrganization.spec.organizationOwnerTeams includes provided team
ensure_org_has_owner_team() {
  local team=$1
  local ns=${2:-${NAMESPACE}}
  local org_name
  org_name=$(get_org_resource_name "${ns}")
  [[ -z "$org_name" ]] && { echo "[$(ts)] WARN: No GithubOrganization resource found to patch owners in ${ns}" >&2; return 0; }
  # If jq says the team exists already, do nothing
  local current
  current=$(kubectl -n "${ns}" get githuborganization "$org_name" -o json)
  if printf '%s' "$current" | jq -e --arg t "$team" '.spec.organizationOwnerTeams // [] | index($t) != null' >/dev/null 2>&1; then
    return 0
  fi
  # Compute new array and patch
  local new_array
  new_array=$(printf '%s' "$current" | jq -c --arg t "$team" '(.spec.organizationOwnerTeams // []) + [$t]')
  log_step "Patching GithubOrganization in ${ns} to include owner team '${team}'"
  kubectl -n "${ns}" patch githuborganization "$org_name" --type=merge -p "{\"spec\":{\"organizationOwnerTeams\":${new_array}}}"
}

# Wait until GitHub org admins include the given username.
# In mock mode the authoritative check is the GithubOrganization status rather
# than the GitHub API, because the mock server only returns seeded owners unless
# the controller has already called PUT /memberships/{user} — which requires a
# full GithubOrganization reconcile cycle that may lag.  Checking
# status.organizationOwners is equivalent: the controller writes that field when
# it successfully promotes the user on GitHub (or on the mock).
wait_for_org_admin() {
  local username=$1
  local timeout_sec=${E2E_TIMEOUT:-180}
  local interval=${E2E_INTERVAL:-3}
  local start=$(date +%s)
  log_step "Waiting for user to be an org admin on GitHub: ${username}"

  if [[ "${USE_MOCK_GITHUB:-false}" == "true" ]]; then
    # Mock mode: poll GithubOrganization.status.organizationOwners (K8s-side),
    # then verify via the mock API as a secondary confirmation.
    local org_name
    org_name=$(get_org_resource_name "${NAMESPACE}")
    while true; do
      if [[ -n "$org_name" ]]; then
        local found_k8s
        found_k8s=$(kubectl -n "${NAMESPACE}" get githuborganization "$org_name" \
          -o json 2>/dev/null \
          | jq -r --arg u "$username" \
              '.status.organizationOwners // [] | map(select(.githubUsername==$u)) | length') || found_k8s=0
        if [[ "$found_k8s" -gt 0 ]]; then
          log_info "Confirmed org admin via GithubOrganization status (mock mode): ${username}"
          return 0
        fi
      fi
      # Also accept a match via the mock API (controller may have already called PUT /memberships)
      local rc
      rc=$(github_list_org_admins)
      if [[ "$rc" == "200" ]]; then
        if jq -e --arg u "$username" '.[] | select(.login==$u)' /tmp/admins.json >/dev/null 2>&1; then
          log_info "Confirmed org admin on mock GitHub API: ${username}"
          return 0
        fi
      fi
      local now=$(date +%s)
      # Debug: also check mock membership endpoint directly (shows if PUT was received)
      if e2e_verbose_true; then
        local mock_api="${GITHUB_API:-}"
        if [[ -n "$mock_api" ]]; then
          local mem_role
          mem_role=$(curl -fsS -H "Authorization: token ${GITHUB_TOKEN:-mock-token}" \
            -H "Accept: application/vnd.github+json" \
            "${mock_api}/orgs/$(read_env_var ORGANIZATION)/memberships/${username}" \
            2>/dev/null | jq -r '.role // "unknown"' 2>/dev/null || echo "unknown")
          log_observe "mock /memberships/${username} role=${mem_role} (PUT reached mock: $([ "$mem_role" == "admin" ] && echo yes || echo no))"
        fi
      fi
      if (( now - start >= timeout_sec )); then
        echo "[$(ts)] ERROR: Timeout waiting for ${username} to be org admin (mock mode)" >&2
        if [[ -n "$org_name" ]]; then
          echo "[$(ts)] DEBUG: GithubOrganization.status.organizationOwners:" >&2
          kubectl -n "${NAMESPACE}" get githuborganization "$org_name" -o json | jq '.status.organizationOwners' >&2 || true
          echo "[$(ts)] DEBUG: GithubOrganization.status.operations.organizationOwnerOperations:" >&2
          kubectl -n "${NAMESPACE}" get githuborganization "$org_name" -o json | jq '.status.operations.organizationOwnerOperations' >&2 || true
        fi
        echo "[$(ts)] DEBUG: Last controller logs:" >&2
        kubectl -n "${NAMESPACE}" logs deploy/repo-guard-controller-manager --tail=60 2>/dev/null | grep -i "owner\|admin\|membership\|organizationOwner\|ChangeToOwner\|organization owner" >&2 || true
        return 1
      fi
      if e2e_verbose_true; then log_observe "${username} not in org owners yet (retrying, mock mode)"; fi
      sleep "$interval"
    done
  fi

  while true; do
    local rc
    rc=$(github_list_org_admins)
    if [[ "$rc" == "200" ]]; then
      if jq -e --arg u "$username" '.[] | select(.login==$u)' /tmp/admins.json >/dev/null 2>&1; then
        log_info "Confirmed org admin on GitHub: ${username}"
        return 0
      fi
      if e2e_verbose_true; then log_observe "${username} not in admins yet (retrying)"; fi
    else
      echo "[$(ts)] WARN: Failed to list org admins (HTTP ${rc}); will retry" >&2
    fi
    local now=$(date +%s)
    if (( now - start >= timeout_sec )); then
      echo "[$(ts)] ERROR: Timeout waiting for ${username} to be org admin" >&2
      cat /tmp/admins.json >&2 || true
      return 1
    fi
    sleep "$interval"
  done
}

# Drive owner flow: ensure owner greenhouse team has member, then verify admin on GitHub
run_owner_scenario() {
  local ns=${1:-${NAMESPACE}}
  ensure_jq
  local OWNER_TEAM OWNER_GH_ID OWNER_GH_USER ORG GITHUB_NAME
  OWNER_TEAM=$(read_env_var ORGANIZATION_OWNER_TEAM)
  OWNER_GH_ID=$(read_env_var ORGANIZATION_OWNER_GREENHOUSE_ID)
  OWNER_GH_USER=$(read_env_var ORGANIZATION_OWNER_USER)
  ORG=$(read_env_var ORGANIZATION)
  GITHUB_NAME=$(get_github_name "${ns}")

  if [[ -z "$OWNER_TEAM" || -z "$OWNER_GH_USER" ]]; then
    log_info "Owner scenario skipped: ORGANIZATION_OWNER_TEAM or ORGANIZATION_OWNER_USER not set"
    return 0
  fi

  # Fallback for greenhouse id if not given: reuse LDAP internal username
  if [[ -z "$OWNER_GH_ID" ]]; then
    OWNER_GH_ID=$(read_env_var LDAP_GROUP_PROVIDER_USER_INTERNAL_USERNAME)
  fi

  log_step "Owner scenario in ${ns}: team=${OWNER_TEAM}, greenhouseID=${OWNER_GH_ID}, githubUser=${OWNER_GH_USER}"
  # Ensure Greenhouse Team CR exists (idempotent) and org is configured to use it for owners
  apply_greenhouse_team "$OWNER_TEAM" "${ns}" || true
  ensure_org_has_owner_team "$OWNER_TEAM" "${ns}"
  # Patch status members for owner team
  patch_greenhouse_team_members "$OWNER_TEAM" "$OWNER_GH_ID" "${ns}"

  # Wait for GithubTeam CR to exist (rendered by Helm) and for 1 member to appear in status
  local GT_OWNER
  if [[ -n "$GITHUB_NAME" ]]; then
    GT_OWNER=$(mk_gt_name "$GITHUB_NAME" "$ORG" "$OWNER_TEAM")
    log_info "Waiting for GithubTeam resource: ${GT_OWNER} in ${ns}"
    wait_for_resource githubteam "$GT_OWNER" "${ns}" || true
    wait_for_members_count "$GT_OWNER" 1 "${ns}" || true
  fi

  # Optionally observe Kubernetes-side owner state
  if kubectl -n "${ns}" get githuborganization -o json 2>/dev/null | jq -e '.items | length > 0' >/dev/null 2>&1; then
    log_step "Observing GithubOrganization owners state (best-effort) in ${ns}"
    kubectl -n "${ns}" get githuborganization -o json | jq -r '.items[0].status.organizationOwners // [] | .[] | "\(.githubUsername) (\(.id))"' || true
  fi

  # Verify on GitHub that owner user is an org admin (authoritative)
  wait_for_org_admin "$OWNER_GH_USER"

  # --- Add a new member to the same owner team and verify propagation ---
  local NEW_OWNER_GH_ID NEW_OWNER_GH_USER
  NEW_OWNER_GH_ID=$(read_env_var USER_1_GREENHOUSE_ID)
  NEW_OWNER_GH_USER=$(read_env_var USER_1_GITHUB_USERNAME)
  if [[ -n "$NEW_OWNER_GH_ID" && -n "$NEW_OWNER_GH_USER" ]]; then
    log_step "Owner scenario (extend) in ${ns}: add second member to owner team -> ${NEW_OWNER_GH_ID}/${NEW_OWNER_GH_USER}"
    # Patch owner team to contain two members now
    patch_greenhouse_team_members "$OWNER_TEAM" "$OWNER_GH_ID,$NEW_OWNER_GH_ID" "${ns}"
    # Wait for Kubernetes GithubTeam status to reflect 2 members
    if [[ -n "$GT_OWNER" ]]; then
      wait_for_members_count "$GT_OWNER" 2 "${ns}" || true
    fi
    # Verify on GitHub the new user also becomes an org admin
    wait_for_org_admin "$NEW_OWNER_GH_USER"
  else
    log_info "Owner scenario (extend) in ${ns}: USER_1 mapping not provided; skipping add-second-member step"
  fi
}

wait_for_members_count() {
  local gt_name=$1
  local expected=$2
  local ns=${3:-${NAMESPACE}}
  local timeout_sec=${E2E_TIMEOUT:-180}
  local interval=${E2E_INTERVAL:-3}
  local start=$(date +%s)
  # Apply a trigger label before starting the expectation wait to provoke a reconcile
  bump_trigger_label "${gt_name}" "${ns}"
  log_expect "GithubTeam/${gt_name} members count == ${expected} in ${ns}"
  local observed=0
  while true; do
    local count
    count=$(kubectl -n "${ns}" get githubteam "${gt_name}" -o json 2>/dev/null | jq -r '.status.members | length // 0')
    if [[ "$count" == "$expected" ]]; then
      if e2e_verbose_true; then
        local members
        members=$(kubectl -n "${ns}" get githubteam "${gt_name}" -o json 2>/dev/null | jq -r '.status.members // [] | map("\(.githubUsername) (\(.id))") | join(", ")')
        log_observe "GithubTeam/${gt_name} count=${count} members=[${members}]"
      fi
      return 0
    fi
    observed=$((observed+1))
    # If observed 10 times without convergence, bump trigger again to nudge reconcile
    if (( observed % 10 == 0 )); then
      log_info "No convergence after ${observed} observations; re-triggering reconcile"
      bump_trigger_label "${gt_name}" "${ns}"
    fi
    local now=$(date +%s)
    if (( now - start >= timeout_sec ));
    then
      echo "[$(ts)] ERROR: Timeout waiting for GithubTeam/${gt_name} members count ${expected} in ${ns}. Last count=${count}" >&2
      local gt_json
      gt_json=$(kubectl -n "${ns}" get githubteam "${gt_name}" -o json 2>/dev/null)
      if [[ -n "$gt_json" ]]; then
        local gt_status
        gt_status=$(echo "$gt_json" | jq -r '.status | "members: \([.members[]? | "\(.githubUsername) (\(.id))"] | join(", ")), conditions: \([.statusConditions.conditions[]? | "\(.type)=\(.status)"] | join(", "))"')
        echo "Status: ${gt_status}" >&2
      fi
      # Show last controller logs to help debugging
      # Operator is in NAMESPACE
      if kubectl -n "${NAMESPACE}" get deploy repo-guard-controller-manager >/dev/null 2>&1; then
        echo "[$(ts)] INFO: Last controller logs:" >&2
        kubectl -n "${NAMESPACE}" logs deploy/repo-guard-controller-manager --tail=120 >&2 || true
      fi
      return 1
    fi
    if e2e_verbose_true; then log_observe "GithubTeam/${gt_name} current count=${count} (waiting for ${expected})"; fi
    sleep "$interval"
  done
}

# Extracted helper to run the teams scenario so it can be reused by cmd_test and cmd_teams
run_teams_scenario() {
  local ns=${1:-${NAMESPACE}}
  # Read inputs
  local ORG TEAM1 TEAM2 USER1 USER2
  ORG=$(read_env_var ORGANIZATION)
  TEAM1=$(read_env_var TEAM_1)
  TEAM2=$(read_env_var TEAM_2)
  USER1=$(read_env_var USER_1)
  USER2=$(read_env_var USER_2)
  local GITHUB_NAME
  GITHUB_NAME=$(get_github_name "${ns}")
  if [[ -z "$GITHUB_NAME" ]]; then
    echo "ERROR: No Github resource found in namespace ${ns}" >&2
    exit 1
  fi

  echo "Using Github=${GITHUB_NAME} in ${ns}, Org=${ORG}, Teams=${TEAM1},${TEAM2}"

  # Ensure Greenhouse Team CRs
  log_step "Ensuring Greenhouse Team CRs exist in ${ns}: ${TEAM1}, ${TEAM2}"
  apply_greenhouse_team "$TEAM1" "${ns}" && log_info "Applied/Ensured Greenhouse Team/${TEAM1} in ${ns}"
  apply_greenhouse_team "$TEAM2" "${ns}" && log_info "Applied/Ensured Greenhouse Team/${TEAM2} in ${ns}"

  # GithubTeam CRs are created by Helm from values (gen-values.sh). Compute names and wait for them.
  local GT1_NAME GT2_NAME
  GT1_NAME=$(mk_gt_name "$GITHUB_NAME" "$ORG" "$TEAM1")
  GT2_NAME=$(mk_gt_name "$GITHUB_NAME" "$ORG" "$TEAM2")
  log_step "Waiting for GithubTeam resources to exist in ${ns}: ${GT1_NAME}, ${GT2_NAME}"
  wait_for_resource githubteam "$GT1_NAME" "${ns}"
  wait_for_resource githubteam "$GT2_NAME" "${ns}"

  log_step "Scenario: drive membership via Greenhouse status for ${GT1_NAME} (TEAM_1=${TEAM1}) in ${ns}"

  # 1) Start with 1 member (USER1)
  kubectl -n "${ns}" get team "$TEAM1" >/dev/null
  log_step "Patching Greenhouse Team/${TEAM1} status in ${ns} to members=[${USER1}]"
  kubectl -n "${ns}" patch team "$TEAM1" --type=merge --subresource=status -p "$(jq -nc --arg u "$USER1" '{status:{members:[{id:$u, email:($u+"@example.com"), firstName:$u, lastName:$u}], statusConditions: {conditions: []}}}')"
  wait_for_members_count "$GT1_NAME" 1 "${ns}"

  # 2) Add USER2 -> expect 2 members
  log_step "Patching Greenhouse Team/${TEAM1} status in ${ns} to members=[${USER1}, ${USER2}]"
  kubectl -n "${ns}" patch team "$TEAM1" --type=merge --subresource=status -p "$(jq -nc --arg u1 "$USER1" --arg u2 "$USER2" '{status:{members:[{id:$u1, email:($u1+"@example.com"), firstName:$u1, lastName:$u1},{id:$u2, email:($u2+"@example.com"), firstName:$u2, lastName:$u2}], statusConditions: {conditions: []}}}')"
  wait_for_members_count "$GT1_NAME" 2 "${ns}"

  # 3) Remove first (keep USER2) -> expect 1
  log_step "Patching Greenhouse Team/${TEAM1} status in ${ns} to members=[${USER2}] (removing ${USER1})"
  kubectl -n "${ns}" patch team "$TEAM1" --type=merge --subresource=status -p "$(jq -nc --arg u2 "$USER2" '{status:{members:[{id:$u2, email:($u2+"@example.com"), firstName:$u2, lastName:$u2}], statusConditions: {conditions: []}}}')"
  wait_for_members_count "$GT1_NAME" 1 "${ns}"

  log_step "Scenario: label toggles on ${GT1_NAME} in ${ns}"
  # Disable removal; try to remove member in Greenhouse -> should remain 1
  log_step "Setting label repo-guard.cloudoperators.dev/removeUser=false on GithubTeam/${GT1_NAME} in ${ns}"
  kubectl -n "${ns}" patch githubteam "$GT1_NAME" --type merge -p '{"metadata":{"labels":{"repo-guard.cloudoperators.dev/removeUser":"false"}}}'
  kubectl -n "${ns}" patch team "$TEAM1" --type=merge --subresource=status -p '{"status":{"members":[], "statusConditions": {"conditions": []}}}'
  # Wait briefly and assert still 1
  if e2e_verbose_true; then log_expect "GithubTeam/${GT1_NAME} in ${ns} to remain at count=1 despite empty Greenhouse members (remove disabled)"; fi
  # sleep 5
  wait_for_members_count "$GT1_NAME" 1 "${ns}"

  # Disable addition; add USER1 back in Greenhouse -> count should stay 1
  log_step "Setting label repo-guard.cloudoperators.dev/addUser=false on GithubTeam/${GT1_NAME} in ${ns}"
  kubectl -n "${ns}" patch githubteam "$GT1_NAME" --type merge -p '{"metadata":{"labels":{"repo-guard.cloudoperators.dev/addUser":"false"}}}'
  kubectl -n "${ns}" patch team "$TEAM1" --type=merge --subresource=status -p "$(jq -nc --arg u1 "$USER1" '{status:{members:[{id:$u1, email:($u1+"@example.com"), firstName:$u1, lastName:$u1}], statusConditions: {conditions: []}}}')"
  if e2e_verbose_true; then log_expect "GithubTeam/${GT1_NAME} in ${ns} to remain at count=1 despite Greenhouse adding ${USER1} (add disabled)"; fi
  wait_for_members_count "$GT1_NAME" 1 "${ns}"

  # Re-enable both and converge to two members
  log_step "Re-enabling addUser/removeUser on GithubTeam/${GT1_NAME} in ${ns}"
  kubectl -n "${ns}" patch githubteam "$GT1_NAME" --type merge -p '{"metadata":{"labels":{"repo-guard.cloudoperators.dev/addUser":"true","repo-guard.cloudoperators.dev/removeUser":"true"}}}'
  kubectl -n "${ns}" patch team "$TEAM1" --type=merge --subresource=status -p "$(jq -nc --arg u1 "$USER1" --arg u2 "$USER2" '{status:{members:[{id:$u1, email:($u1+"@example.com"), firstName:$u1, lastName:$u1},{id:$u2, email:($u2+"@example.com"), firstName:$u2, lastName:$u2}], statusConditions: {conditions: []}}}')"
  wait_for_members_count "$GT1_NAME" 2 "${ns}"

  log_step "Quick sanity for ${GT2_NAME} in ${ns}: patch Greenhouse Team/${TEAM2} to one member [${USER1}] and verify"
  kubectl -n "${ns}" patch team "$TEAM2" --type=merge --subresource=status -p "$(jq -nc --arg u "$USER1" '{status:{members:[{id:$u, email:($u+"@example.com"), firstName:$u, lastName:$u}], statusConditions: {conditions: []}}}')"
  wait_for_members_count "$GT2_NAME" 1 "${ns}"

  if [[ "${E2E_KEEP:-true}" != "true" ]]; then
    log_info "Cleanup note: resources retained for inspection by default (set E2E_KEEP=false to enable auto-cleanup)"
  else
    log_info "E2E_KEEP=true set; leaving all resources"
  fi
  log_step "Teams scenario completed"
}

# ------------------------------
# Provider-backed scenarios (LDAP / HTTP / Static)
# ------------------------------

# Wait until GitHub team membership matches expectation (HTTP 204 or 200).
# Args: <team_slug> <username> <friendly_name>
wait_for_github_team_member() {
  local team_slug=$1
  local username=$2
  local friendly=$3
  local timeout_sec=${E2E_TIMEOUT:-180}
  local interval=${E2E_INTERVAL:-5}
  local start=$(date +%s)

  log_step "Waiting for user to be a member of team '${friendly}' (${team_slug}) on GitHub: ${username}"
  while true; do
    local code
    code=$(github_check_team_member "$team_slug" "$username")
    if [[ "$code" == "200" || "$code" == "204" ]]; then
      log_info "Confirmed membership on GitHub: ${username} in ${friendly}"
      return 0
    fi

    if e2e_verbose_true; then log_observe "${username} not in ${friendly} yet (HTTP ${code}) (retrying)"; fi

    local now=$(date +%s)
    if (( now - start >= timeout_sec )); then
      echo "[$(ts)] ERROR: Timeout waiting for ${username} to be member of ${friendly} on GitHub" >&2
      cat /tmp/tm.json >&2 || true
      return 1
    fi
    sleep "$interval"
  done
}

# Refresh team list and locate slugs. Retries if some slugs are not found yet.
# Args: <ldap_name> <http_name> <static_name>
wait_for_github_team_slugs() {
  local ldap_name=$1 http_name=$2 static_name=$3
  local timeout_sec=${E2E_TIMEOUT:-180}
  local interval=${E2E_INTERVAL:-5}
  local start=$(date +%s)

  log_step "Waiting for team slugs to be available on GitHub: ${ldap_name}, ${http_name}, ${static_name}"
  while true; do
    local code
    code=$(github_fetch_teams_json)
    if [[ "$code" == "200" ]]; then
      local l h s
      l=$(github_find_team "$ldap_name")
      h=$(github_find_team "$http_name")
      s=$(github_find_team "$static_name")

      local missing=()
      [[ -n "$ldap_name" && ( -z "$l" || "$l" == "null" ) ]] && missing+=("$ldap_name")
      [[ -n "$http_name" && ( -z "$h" || "$h" == "null" ) ]] && missing+=("$http_name")
      [[ -n "$static_name" && ( -z "$s" || "$s" == "null" ) ]] && missing+=("$static_name")

      if [[ ${#missing[@]} -eq 0 ]]; then
        # Use stderr for info logs to avoid polluting stdout
        log_info "All team slugs found" >&2
        # Print ONLY the slugs to stdout, space-separated
        echo "${l} ${h} ${s}"
        return 0
      fi
      if e2e_verbose_true; then log_observe "Some team slugs missing yet: ${missing[*]} (retrying)"; fi
    else
      if e2e_verbose_true; then log_observe "Failed to fetch teams (HTTP ${code}) (retrying)"; fi
    fi

    local now=$(date +%s)
    if (( now - start >= timeout_sec )); then
      echo "[$(ts)] ERROR: Timeout waiting for team slugs on GitHub" >&2
      cat /tmp/teams.json >&2 || true
      return 1
    fi
    sleep "$interval"
  done
}

run_provider_scenarios() {
  local ORG=$(read_env_var ORGANIZATION)
  local LDAP_TEAM_NAME=$(read_env_var LDAP_GROUP_PROVIDER_TEAM_NAME)
  local LDAP_USER_GH=$(read_env_var LDAP_GROUP_PROVIDER_USER_GITHUB_USERNAME)
  local HTTP_TEAM_NAME=$(read_env_var EMP_HTTP_TEAM_NAME)
  local HTTP_USER_GH=$(read_env_var EMP_HTTP_USER_GITHUB_USERNAME)
  local STATIC_TEAM_NAME=$(read_env_var EMP_STATIC_TEAM_NAME)
  local STATIC_USER_GH=$(read_env_var EMP_STATIC_USER_GITHUB_USERNAME)

  # Refresh team list and locate slugs
  local slugs
  slugs=$(wait_for_github_team_slugs "$LDAP_TEAM_NAME" "$HTTP_TEAM_NAME" "$STATIC_TEAM_NAME" | tail -n1)
  local ldap_slug http_slug static_slug
  ldap_slug=$(echo "$slugs" | cut -d' ' -f1)
  http_slug=$(echo "$slugs" | cut -d' ' -f2)
  static_slug=$(echo "$slugs" | cut -d' ' -f3)

  # LDAP team membership check
  if [[ -n "$LDAP_USER_GH" && -n "$ldap_slug" && "$ldap_slug" != "null" ]]; then
    wait_for_github_team_member "$ldap_slug" "$LDAP_USER_GH" "${LDAP_TEAM_NAME}"
  fi

  # Generic HTTP provider team membership check
  if [[ -n "$HTTP_USER_GH" && -n "$http_slug" && "$http_slug" != "null" ]]; then
    wait_for_github_team_member "$http_slug" "$HTTP_USER_GH" "${HTTP_TEAM_NAME}"
  fi

  # Static provider team membership check
  if [[ -n "$STATIC_USER_GH" && -n "$static_slug" && "$static_slug" != "null" ]]; then
    wait_for_github_team_member "$static_slug" "$STATIC_USER_GH" "${STATIC_TEAM_NAME}"
  fi

  log_info "Provider-backed scenarios passed"
  section_end
}

cmd_teams() {
  section_begin "Teams scenario"
  check_prereqs
  ensure_jq
  # Ensure cluster and namespaces
  cmd_up
  log_step "Ensuring namespaces exist: ${NAMESPACE}, ${SECONDARY_NAMESPACE}"
  kubectl get ns "${NAMESPACE}" >/dev/null 2>&1 || kubectl create ns "${NAMESPACE}"
  kubectl get ns "${SECONDARY_NAMESPACE}" >/dev/null 2>&1 || kubectl create ns "${SECONDARY_NAMESPACE}"

  # Ensure Helm release installed (basic check: deployment exists)
  if ! kubectl -n "${NAMESPACE}" get deploy -l app.kubernetes.io/name=repo-guard >/dev/null 2>&1; then
    log_info "Helm release not detected; running install first"
    cmd_install
  fi
  run_teams_scenario "${NAMESPACE}"
  run_teams_scenario "${SECONDARY_NAMESPACE}"
  section_end
}

main() {
  cmd=${1:-}
  case "$cmd" in
    up) shift; cmd_up "$@" ;;
    down) shift; cmd_down "$@" ;;
    install-crds) shift; ensure_kubeconfig_env; cmd_install_crds "$@" ;;
    install) shift; ensure_kubeconfig_env; cmd_install "$@" ;;
    install-dry-run) shift; ensure_kubeconfig_env; cmd_install_dry_run "$@" ;;
    teams|teams-test) shift; ensure_kubeconfig_env; cmd_teams "$@" ;;
    test) shift; ensure_kubeconfig_env; cmd_test "$@" ;;
    image-build) shift; build_image "$@" ;;
    github-cleanup) shift; ensure_kubeconfig_env; cmd_github_cleanup "$@" ;;
    *) usage; exit 1 ;;
  esac
}

main "$@"

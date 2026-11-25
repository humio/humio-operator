#!/usr/bin/env bash
declare -r kindest_node_image_multiplatform_amd64_arm64=${E2E_KIND_K8S_VERSION:-kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5}
declare -r kind_version=0.33.0
declare -r go_version=1.26.10
declare -r helm_version=3.14.4
declare -r kubectl_version=1.34.0
declare -r jq_version=1.7.1
declare -r yq_version=4.45.2
declare -r default_cert_manager_version=1.12.12
declare -r bin_dir=$(pwd)/tmp
declare -r kubectl=$bin_dir/kubectl
declare -r helm=$bin_dir/helm
declare -r kind=$bin_dir/kind
declare -r jq=$bin_dir/jq
declare -r yq=$bin_dir/yq
declare -r go=$bin_dir/go

PATH=$bin_dir/goinstall/bin:$bin_dir:/usr/local/go/bin:$PATH
GOBIN=$bin_dir

start_kind_cluster() {
  # grep -x, because an unrelated cluster whose name merely CONTAINS "kind" must not count as
  # this one. The cluster created below is named exactly "kind". Do NOT add -q: this script runs
  # under `set -o pipefail`, and -q makes grep exit on the first match, which SIGPIPEs
  # `kind get clusters` and fails the whole pipeline, so an existing cluster reads as absent.
  if $kind get clusters | grep -x kind ; then
    # The cluster exists, but the current kubeconfig context may point at a completely
    # different cluster. Every $kubectl and $helm call in this script is context-sensitive and
    # none of them pass --context, so without this switch a rerun installs charts, server-side
    # applies the CRDs and runs the test pod against whatever cluster happens to be selected —
    # and cleanup_kind_cluster then DELETES the CRDs there, cascading to every Humio CR in that
    # cluster.
    $kubectl config use-context kind-kind

    if ! $kubectl get daemonset -n kube-system kindnet ; then
      echo "Cluster unavailable or not using a kind cluster. Only kind clusters are supported!"
      exit 1
    fi

    return
  fi

  $kind create cluster --name kind --config hack/kind-config.yaml --image $kindest_node_image_multiplatform_amd64_arm64 --wait 300s

  sleep 5

  if ! $kubectl get daemonset -n kube-system kindnet ; then
    echo "Cluster unavailable or not using a kind cluster. Only kind clusters are supported!"
    exit 1
  fi

  $kubectl patch clusterrolebinding cluster-admin --type='json' -p='[{"op": "add", "path": "/subjects/1", "value": {"kind": "ServiceAccount", "name": "default", "namespace": "default" } }]'
}

cleanup_kind_cluster() {
  if [[ $preserve_kind_cluster == "true" ]]; then
    $kubectl delete --grace-period=1 pod test-pod --ignore-not-found=true
    $kubectl delete -k config/crd/ --ignore-not-found=true
    $kubectl delete -k config/rbac/ --ignore-not-found=true
  else
    $kind delete cluster --name kind
  fi
}

# Re-sign a freshly downloaded binary with an ad-hoc signature.
#
# On Apple Silicon a curl'ed Mach-O arm64 binary is SIGKILLed on first exec (exit 137) even
# though `codesign -v` reports its shipped signature as valid. Re-signing it ad-hoc is what
# makes it runnable; `xattr -cr` does NOT (Darwin 25.6.0). Without this,
# every install_* function below downloads a binary that the next line cannot run.
sign_if_darwin() {
  [ "$(uname -o)" = Darwin ] || return 0
  codesign --force --sign - "$1"
}

install_kind() {
  if [ -f $kind ]; then
    $kind version | grep -E "^kind v${kind_version}" && return
  fi

  if [ $(uname -o) = Darwin ]; then
    # For Intel Macs
    [ $(uname -m) = x86_64 ] && curl -Lo $kind https://kind.sigs.k8s.io/dl/v${kind_version}/kind-darwin-amd64
    # For M1 / ARM Macs
    [ $(uname -m) = arm64 ] && curl -Lo $kind https://kind.sigs.k8s.io/dl/v${kind_version}/kind-darwin-arm64
  else
    echo "Assuming Linux"
    # For AMD64 / x86_64
    [ $(uname -m) = x86_64 ] && curl -Lo $kind https://kind.sigs.k8s.io/dl/v${kind_version}/kind-linux-amd64
    # For ARM64
    [ $(uname -m) = aarch64 ] && curl -Lo $kind https://kind.sigs.k8s.io/dl/v${kind_version}/kind-linux-arm64
  fi
  chmod +x $kind
  sign_if_darwin $kind
  $kind version
}

install_kubectl() {
  if [ -f $kubectl ]; then
    # The old `GitVersion:"v..."` form this used to grep for
    # has not been printed by `kubectl version --client` for several releases, so the check
    # never matched and kubectl was re-downloaded on every run.
    $kubectl version --client | grep -E "^Client Version: v${kubectl_version}$" && return
  fi

  if [ $(uname -o) = Darwin ]; then
    # For Intel Macs
    [ $(uname -m) = x86_64 ] && curl -Lo $kubectl https://dl.k8s.io/release/v${kubectl_version}/bin/darwin/amd64/kubectl
    # For M1 / ARM Macs
    [ $(uname -m) = arm64 ] && curl -Lo $kubectl https://dl.k8s.io/release/v${kubectl_version}/bin/darwin/arm64/kubectl
  else
    echo "Assuming Linux"
    # For AMD64 / x86_64
    [ $(uname -m) = x86_64 ] && curl -Lo $kubectl https://dl.k8s.io/release/v${kubectl_version}/bin/linux/amd64/kubectl
    # For ARM64
    [ $(uname -m) = aarch64 ] && curl -Lo $kubectl https://dl.k8s.io/release/v${kubectl_version}/bin/linux/arm64/kubectl
  fi
  chmod +x $kubectl
  [ "$(uname -o)" = Darwin ] && xattr -cr $kubectl 2>/dev/null || true
  sign_if_darwin $kubectl
  $kubectl version --client
}

install_helm() {
  if [ -f $helm ]; then
    $helm version --short | grep -E "^v${helm_version}" && return
  fi

  if [ $(uname -o) = Darwin ]; then
    # For Intel Macs
    [ $(uname -m) = x86_64 ] && curl -Lo $helm.tar.gz https://get.helm.sh/helm-v${helm_version}-darwin-amd64.tar.gz && tar -zxvf $helm.tar.gz -C $bin_dir && mv $bin_dir/darwin-amd64/helm $helm && rm -r $bin_dir/darwin-amd64
    # For M1 / ARM Macs
    [ $(uname -m) = arm64 ] && curl -Lo $helm.tar.gz https://get.helm.sh/helm-v${helm_version}-darwin-arm64.tar.gz && tar -zxvf $helm.tar.gz -C $bin_dir && mv $bin_dir/darwin-arm64/helm $helm && rm -r $bin_dir/darwin-arm64
  else
    echo "Assuming Linux"
    # For AMD64 / x86_64
    [ $(uname -m) = x86_64 ] && curl -Lo $helm.tar.gz https://get.helm.sh/helm-v${helm_version}-linux-amd64.tar.gz && tar -zxvf $helm.tar.gz -C $bin_dir && mv $bin_dir/linux-amd64/helm $helm && rm -r $bin_dir/linux-amd64
    # For ARM64
    [ $(uname -m) = aarch64 ] && curl -Lo $helm.tar.gz https://get.helm.sh/helm-v${helm_version}-linux-arm64.tar.gz && tar -zxvf $helm.tar.gz -C $bin_dir && mv $bin_dir/linux-arm64/helm $helm && rm -r $bin_dir/linux-arm64
  fi
  rm $helm.tar.gz
  chmod +x $helm
  sign_if_darwin $helm
  $helm version
}

install_jq() {
  if [ $(uname -o) = Darwin ]; then
    # For Intel Macs
    [ $(uname -m) = x86_64 ] && curl -Lo $jq https://github.com/jqlang/jq/releases/download/jq-${jq_version}/jq-macos-amd64
    # For M1 / ARM Macs
    [ $(uname -m) = arm64 ] && curl -Lo $jq https://github.com/jqlang/jq/releases/download/jq-${jq_version}/jq-macos-arm64
  else
    echo "Assuming Linux"
    # For AMD64 / x86_64
    [ $(uname -m) = x86_64 ] && curl -Lo $jq https://github.com/jqlang/jq/releases/download/jq-${jq_version}/jq-linux-amd64
    # For ARM64
    [ $(uname -m) = aarch64 ] && curl -Lo $jq https://github.com/jqlang/jq/releases/download/jq-${jq_version}/jq-linux-arm64
  fi
  chmod +x $jq
  sign_if_darwin $jq
  $jq --version
}

install_yq() {
  if [ $(uname -o) = Darwin ]; then
    # For Intel Macs
    [ $(uname -m) = x86_64 ] && curl -Lo $yq https://github.com/mikefarah/yq/releases/download/v${yq_version}/yq_darwin_amd64
    # For M1 / ARM Macs
    [ $(uname -m) = arm64 ] && curl -Lo $yq https://github.com/mikefarah/yq/releases/download/v${yq_version}/yq_darwin_arm64
  else
    echo "Assuming Linux"
    # For AMD64 / x86_64
    [ $(uname -m) = x86_64 ] && curl -Lo $yq https://github.com/mikefarah/yq/releases/download/v${yq_version}/yq_linux_amd64
    # For ARM64
    [ $(uname -m) = aarch64 ] && curl -Lo $yq https://github.com/mikefarah/yq/releases/download/v${yq_version}/yq_linux_arm64
  fi
  chmod +x $yq
  sign_if_darwin $yq
  $yq --version
}

install_ginkgo() {
  go install github.com/onsi/ginkgo/v2/ginkgo
  ginkgo version
}

wait_for_pod() {
  while [[ $($kubectl get pods $@ -o 'jsonpath={..status.conditions[?(@.type=="Ready")].status}') != "True" ]]
  do
    echo "Waiting for pod to become Ready"
    $kubectl get pods -A
    $kubectl describe pod $@
    sleep 10
  done
}

preload_container_images() {
  if [[ $dummy_logscale_image == "true" ]]; then
    # Build dummy images and preload them
    make docker-build-dummy IMG=humio/humio-core:dummy
    make docker-build-helper IMG=humio/humio-operator-helper:dummy
    $kind load docker-image humio/humio-core:dummy &
    $kind load docker-image humio/humio-operator-helper:dummy &
    grep --only-matching --extended-regexp "humio/humio-core:[0-9.]+" internal/controller/versions/versions.go | awk '{print $1"-dummy"}' | xargs -I{} docker tag humio/humio-core:dummy {}
    grep --only-matching --extended-regexp "humio/humio-core:[0-9.]+" internal/controller/versions/versions.go | awk '{print $1"-dummy"}' | xargs -I{} kind load docker-image {}
    grep --only-matching --extended-regexp "humio/humio-operator-helper:[^\"]+" internal/controller/versions/versions.go | awk '{print $1"-dummy"}' | xargs -I{} docker tag humio/humio-operator-helper:dummy {}
    grep --only-matching --extended-regexp "humio/humio-operator-helper:[^\"]+" internal/controller/versions/versions.go | awk '{print $1"-dummy"}' | xargs -I{} kind load docker-image {}
  else
    # Extract container image tags used by tests from go source
    BASE_IMAGE_PIPELINE="grep 'Version\s*=\s*\"' internal/controller/versions/versions.go | grep -v oldUnsupportedHumioVersion | grep -v 1.x.x"
    if [[ ${local_helper_build:-true} == "true" ]]; then
      # Exclude helper images since we build those locally
      TEST_CONTAINER_IMAGES=$(eval "$BASE_IMAGE_PIPELINE | grep -v humio-operator-helper" | cut -d '"' -f 2 | sort -u)
    else
      # Include all images
      TEST_CONTAINER_IMAGES=$(eval "$BASE_IMAGE_PIPELINE" | cut -d '"' -f 2 | sort -u)
    fi

    # Pull all images in parallel first
    for image in $TEST_CONTAINER_IMAGES
    do
      $docker pull $image &
    done
    wait

    # Then load them into Kind in parallel
    for image in $TEST_CONTAINER_IMAGES
    do
      $kind load docker-image --name kind $image || echo "Warning: Failed to load $image, continuing..." &
    done
    wait
  fi

  # Preload image we will run e2e tests from within
  # No --no-cache: test.Dockerfile downloads modules in their own layer (keyed on go.mod/go.sum), so
  # unchanged dependencies are reused instead of downloaded and compiled on every run.
  $docker build --pull -t testcontainer -f test.Dockerfile .
  $kind load docker-image testcontainer
}

helm_install_shippers() {
  $helm get metadata log-shipper && return

  # Install components to get observability during execution of tests
  if [[ $humio_hostname != "none" ]] && [[ $humio_ingest_token != "none" ]]; then
    e2eFilterTag=$(cat <<EOF
[FILTER]
    Name    modify
    Match   kube.*
    Set E2E_KIND_K8S_VERSION $kindest_node_image_multiplatform_amd64_arm64
    Set E2E_RUN_REF $e2e_run_ref
    Set E2E_RUN_ID $e2e_run_id
    Set E2E_RUN_ATTEMPT $e2e_run_attempt
    Set GINKGO_LABEL_FILTER $ginkgo_label_filter
EOF
)

    $helm repo add shipper https://humio.github.io/humio-helm-charts
    helm_install_command=(
      $helm install log-shipper shipper/humio-helm-charts
      --set humio-fluentbit.enabled=true
      --set humio-fluentbit.es.port=443
      --set humio-fluentbit.es.tls=true
      --set humio-fluentbit.humioRepoName=operator-e2e
      --set humio-fluentbit.humioHostname=$humio_hostname
      --set humio-fluentbit.token=$humio_ingest_token
      --set humio-metrics.enabled=true
      --set humio-metrics.es.port=9200
      --set humio-metrics.es.tls=true
      --set humio-metrics.es.tls_verify=true
      --set humio-metrics.es.autodiscovery=false
      --set humio-metrics.publish.enabled=false
      --set humio-metrics.humioHostname=$humio_hostname
      --set humio-metrics.token=$humio_ingest_token
    )

    if [[ $docker_username != "none" ]] && [[ $docker_password != "none" ]]; then
      helm_install_command+=(
        --set humio-fluentbit.imagePullSecrets[0].name=regcred
        --set humio-metrics.imagePullSecrets[0].name=regcred
      )
    fi
    ${helm_install_command[@]} --set humio-fluentbit.customFluentBitConfig.e2eFilterTag="$e2eFilterTag"
  fi
}

helm_install_cert_manager() {
  $helm get metadata cert-manager && return

  k8s_server_version=$($kubectl version | grep "Server Version:" | awk '{print $NF}' | sed 's/v//' | cut -d. -f1-2)
  cert_manager_version=v${default_cert_manager_version}
  if [[ ${k8s_server_version} < 1.28 ]] ; then cert_manager_version=v1.11.5 ; fi
  $helm repo add jetstack https://charts.jetstack.io
  $helm repo update
  helm_install_command=(
    $helm install cert-manager jetstack/cert-manager
    --version $cert_manager_version
    --set installCRDs=true
  )

  if [[ $docker_username != "none" ]] && [[ $docker_password != "none" ]]; then
    helm_install_command+=(--set global.imagePullSecrets[0].name=regcred)
  fi

  ${helm_install_command[@]}
}

helm_install_zookeeper_and_kafka() {
  $helm get metadata humio && return

  # Install test dependency: Zookeeper and Kafka
  $helm repo add --force-update humio https://humio.github.io/cp-helm-charts
  helm_install_command=(
    $helm install humio humio/cp-helm-charts
    --set cp-zookeeper.servers=1
    --set cp-zookeeper.prometheus.jmx.enabled=false
    --set cp-kafka.brokers=1
    --set cp-kafka.prometheus.jmx.enabled=false
    --set cp-schema-registry.enabled=false
    --set cp-kafka-rest.enabled=false
    --set cp-kafka-connect.enabled=false
    --set cp-ksql-server.enabled=false
    --set cp-control-center.enabled=false
  )

  if [[ $docker_username != "none" ]] && [[ $docker_password != "none" ]]; then
    helm_install_command+=(
      --set cp-zookeeper.imagePullSecrets[0].name=regcred
      --set cp-kafka.imagePullSecrets[0].name=regcred
    )
  fi

  ${helm_install_command[@]}
}

wait_for_kafka_ready () {
    local timeout=300  # 5 minutes
    local interval=10  # 10 seconds
    local elapsed=0

    zookeeper_ready=
    kafka_ready=

    while [ $elapsed -lt $timeout ]; do
      sleep $interval
      elapsed=$((elapsed + interval))
      if kubectl wait --for=condition=ready -l app=cp-zookeeper pod --timeout=30s; then
        zookeeper_ready="true"
      fi
      if kubectl wait --for=condition=ready -l app=cp-kafka pod --timeout=30s; then
        kafka_ready="true"
      fi
      if [ "${zookeeper_ready}" == "true" ] && [ "${kafka_ready}" == "true" ]; then
        sleep 2
        break
      fi
    done
}

kubectl_create_dockerhub_secret() {
  if [[ $docker_username != "none" ]] && [[ $docker_password != "none" ]]; then
    $kubectl create secret docker-registry regcred --docker-server="https://index.docker.io/v1/" --docker-username=$docker_username --docker-password=$docker_password
  fi
}

build_and_load_local_helper_image() {
  echo "Building local helper image with latest code changes..."
  
  # Copy LICENSE into build context (Dockerfile expects it but it lives at repo root)
  cp LICENSE images/helper/LICENSE

  # Build helper image from local code
  $docker build -t humio/humio-operator-helper:local -f images/helper/Dockerfile images/helper/
  
  # Tag with the versions expected by tests
  local helper_versions=$(grep --only-matching --extended-regexp "humio/humio-operator-helper:[^\"]+" internal/controller/versions/versions.go | cut -d: -f2 | tr -d '"')
  
  for version in $helper_versions; do
    echo "Tagging and loading helper image as humio/humio-operator-helper:$version"
    $docker tag humio/humio-operator-helper:local humio/humio-operator-helper:$version
    $kind load docker-image --name kind humio/humio-operator-helper:$version
  done
  
  # Also load the 'local' tag
  $kind load docker-image --name kind humio/humio-operator-helper:local
  
  echo "Local helper image built and loaded into Kind cluster"
}

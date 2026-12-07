#!/bin/bash
# Mount e2e OIDC identities on the image-controller Deployment and pass
# --oidc-identities-file. Idempotent: safe to run when already configured.
set -euo pipefail

NAMESPACE="${IMAGE_CONTROLLER_NAMESPACE:-image-controller}"
DEPLOYMENT="${IMAGE_CONTROLLER_DEPLOYMENT:-image-controller-controller-manager}"
CONFIGMAP_NAME="${OIDC_IDENTITIES_CONFIGMAP:-image-controller-oidc-identities}"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
IDENTITIES_FILE="${OIDC_IDENTITIES_FILE:-${SCRIPT_DIR}/../testdata/oidc-identities.yaml}"
MOUNT_PATH="/etc/oidc"
FLAG="--oidc-identities-file=${MOUNT_PATH}/identities.yaml"

if [[ ! -f "${IDENTITIES_FILE}" ]]; then
  echo "OIDC identities file not found: ${IDENTITIES_FILE}" >&2
  exit 1
fi

if ! kubectl get deployment "${DEPLOYMENT}" -n "${NAMESPACE}" >/dev/null 2>&1; then
  echo "Deployment ${NAMESPACE}/${DEPLOYMENT} not found" >&2
  exit 1
fi

kubectl create configmap "${CONFIGMAP_NAME}" \
  -n "${NAMESPACE}" \
  --from-file=identities.yaml="${IDENTITIES_FILE}" \
  --dry-run=client -o yaml | kubectl apply -f -

ARGS_JSON="$(kubectl get deployment "${DEPLOYMENT}" -n "${NAMESPACE}" -o jsonpath='{.spec.template.spec.containers[0].args}')"
if [[ "${ARGS_JSON}" == *"--oidc-identities-file="* ]]; then
  echo "OIDC identities already configured on ${NAMESPACE}/${DEPLOYMENT}"
else
  kubectl patch deployment "${DEPLOYMENT}" -n "${NAMESPACE}" --type=json -p="[
    {\"op\":\"add\",\"path\":\"/spec/template/spec/volumes/-\",\"value\":{\"name\":\"oidc-identities\",\"configMap\":{\"name\":\"${CONFIGMAP_NAME}\"}}},
    {\"op\":\"add\",\"path\":\"/spec/template/spec/containers/0/volumeMounts/-\",\"value\":{\"name\":\"oidc-identities\",\"mountPath\":\"${MOUNT_PATH}\",\"readOnly\":true}},
    {\"op\":\"add\",\"path\":\"/spec/template/spec/containers/0/args/-\",\"value\":\"${FLAG}\"}
  ]"
fi

kubectl rollout status "deployment/${DEPLOYMENT}" -n "${NAMESPACE}" --timeout=5m
echo "OIDC federation enabled on ${NAMESPACE}/${DEPLOYMENT}"

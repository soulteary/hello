#!/usr/bin/env bash
set -euo pipefail

: "${COSIGN_IDENTITY_REGEXP:?Set the expected GitHub workflow identity.}"

if (( $# < 1 )); then
  echo 'Pass at least one digest-qualified image reference.' >&2
  exit 1
fi

for image; do
  [[ "${image}" =~ @sha256:[0-9a-f]{64}$ ]] || {
    echo "Expected an immutable image digest for ${image}." >&2
    exit 1
  }
  cosign sign --yes "${image}"
done

for image; do
  for attempt in {1..30}; do
    if cosign verify \
      --certificate-identity-regexp "${COSIGN_IDENTITY_REGEXP}" \
      --certificate-oidc-issuer 'https://token.actions.githubusercontent.com' \
      "${image}" >/dev/null; then
      break
    else
      status=$?
    fi
    # Exit 10 indicates a missing signature. All other verification errors fail immediately.
    if [[ "${status}" -ne 10 || "${attempt}" -eq 30 ]]; then
      exit "${status}"
    fi
    echo "Signature for ${image} is not visible yet; retrying in 10 seconds (${attempt}/30)."
    sleep 10
  done
done

#!/usr/bin/env bash
# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# hack/update-codegen.sh: writes the generated code of the API types below api/: copies,
# conversions, defaults, and the OpenAPI definitions that the API server needs. There are no
# typed clients: the client of controller-runtime needs none.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
export GOWORK=off
go mod download k8s.io/code-generator
codegen=$(go list -m -f '{{.Dir}}' k8s.io/code-generator)
# shellcheck disable=SC1091 # it comes with the module
source "${codegen}/kube_codegen.sh"
# The election of the controller's leader needs Leases. Their package is read only.
KUBE_CODEGEN_READONLY_PKGS+=("k8s.io/api/coordination/v1")

kube::codegen::gen_helpers --boilerplate hack/boilerplate.go.txt api
kube::codegen::gen_openapi \
  --output-dir internal/openapi \
  --output-pkg github.com/ectobase/ectobase-provider-ovn/internal/openapi \
  --output-model-name-file zz_generated.model_name.go \
  --update-report \
  --report-filename internal/openapi/api_violations.report \
  --boilerplate hack/boilerplate.go.txt \
  --extra-pkgs k8s.io/api/coordination/v1 \
  api

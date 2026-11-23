// Package e2e holds Vigie's end-to-end tests (ARCHITECTURE.md §11): the real
// engine connected to a kind cluster seeded from testdata/e2e/seed.yaml,
// driven through the real TUI model with teatest.
//
// The tests carry the e2e build tag and skip unless VIGIE_E2E_CONTEXT (or
// VIG_E2E_CONTEXT) names the kubeconfig context to use:
//
//	make kind-up && make e2e
//	VIGIE_E2E_CONTEXT=kind-vigie-dev go test -tags e2e -count=1 ./test/e2e/...
//
// They create and delete throwaway pods in the payments namespace and never
// touch the seeded workloads.
package e2e

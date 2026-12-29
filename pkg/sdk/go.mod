// The SDK is its own module so that a plugin depends on it alone, not on
// Vigie. It is tagged pkg/sdk/vX.Y.Z (docs/adr/0013-plugins-v2.md).
module github.com/theo-mrn/vigie/pkg/sdk

go 1.26.2

require (
	github.com/santhosh-tekuri/jsonschema/v6 v6.0.3
	go.uber.org/goleak v1.3.0
	gopkg.in/yaml.v3 v3.0.1
)

require (
	github.com/kr/text v0.2.0 // indirect
	golang.org/x/text v0.14.0 // indirect
)

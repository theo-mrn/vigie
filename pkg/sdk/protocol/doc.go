// Package protocol is the wire protocol between Vigie and its plugins
// (tiers T2 and, later, T3), specified in docs/plugin-protocol.md.
//
// It is deliberately host-agnostic: Vigie's plugin host and the plugin SDK
// (package github.com/theo-mrn/vigie/pkg/sdk) both build on it, so the two
// ends of a connection always agree on framing, message shapes, error codes
// and permissions.
//
// The package provides:
//
//   - the JSON-RPC 2.0 envelope ([Message], [ID], [Error]) and the error
//     codes of the protocol ([CodePermissionDenied], [CodeNotFound]…);
//   - an LSP-style framed codec ([Reader], [Writer]): every message is
//     preceded by a "Content-Length: N\r\n\r\n" header and is at most
//     [DefaultMaxMessageSize] bytes;
//   - a bidirectional, multiplexed connection ([Conn]) with notifications,
//     cancellation ("$/cancelRequest" mapped to context cancellation),
//     per-method timeouts and graceful close;
//   - the Go types of every method's params and result ([InitializeParams],
//     [ColumnsComputeParams], [K8sPatchParams]…) and the method table
//     ([Methods], [Lookup]) with directions, permissions and timeouts;
//   - the permission grammar ([ParsePermission], [Permission.Allows],
//     [PermissionSet]) and the Secret masking rule ([MaskSecret]).
//
// Nothing in this package renders anything: cells and details are semantic
// ([Cell], [Health], [Attr]); the host applies its theme.
package protocol

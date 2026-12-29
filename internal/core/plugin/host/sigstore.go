package host

import (
	"context"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// SigstoreFunc verifies a Sigstore bundle for sigstore/verify: params
// already checked by protocol.CheckSigstoreVerify. A signature that does not
// verify is a result; an error is for a verification that could not be
// made (no trusted root).
type SigstoreFunc func(ctx context.Context, p protocol.SigstoreVerifyParams) (protocol.SigstoreVerifyResult, error)

// sigstoreVerify serves sigstore/verify. Vigie verifies natively what a
// plugin would otherwise embed a Sigstore library for, in a WebAssembly
// module several times larger.
func (a *api) sigstoreVerify(ctx context.Context, req *protocol.Request) (any, error) {
	var p protocol.SigstoreVerifyParams
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	if err := protocol.CheckSigstoreVerify(p); err != nil {
		return nil, err
	}
	verify := a.in.shared.sigstore
	if verify == nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "this Vigie cannot verify Sigstore signatures")
	}
	res, err := verify(ctx, p)
	if err != nil {
		return nil, protocol.Errorf(protocol.CodeUnavailable, "cannot verify: %s", protocol.SanitizeLine(err.Error(), 300))
	}
	res.Reason = protocol.SanitizeLine(res.Reason, 300)
	return res, nil
}

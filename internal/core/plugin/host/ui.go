package host

import (
	"context"
	"errors"
	"net/url"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// MaxClipboardBytes caps clipboard/write (protocol §12.10).
const MaxClipboardBytes = 1 << 20

var getOpts = metav1.GetOptions{}

func (a *api) uiNotify(req *protocol.Request) (any, error) {
	var p protocol.UINotifyParams
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	switch p.Level {
	case "":
		p.Level = protocol.LevelInfo
	case protocol.LevelInfo, protocol.LevelSuccess, protocol.LevelWarn, protocol.LevelError:
	default:
		return nil, protocol.Errorf(protocol.CodeInvalidParams, "invalid level %q", protocol.SanitizeLine(p.Level, 16))
	}
	if ok, wait := a.notify.take(1); !ok {
		return nil, protocol.NewError(protocol.CodeRateLimited, "ui/notify rate limit exceeded").
			WithData(protocol.ErrorData{RetryAfterMs: wait.Milliseconds(), Reason: "notify-rate"})
	}
	a.in.shared.emit(Event{
		Kind: EventNotify, Plugin: a.in.name, Level: p.Level,
		Message: protocol.SanitizeLine(p.Message, protocol.MaxCellRunes),
	})
	return nil, nil
}

func (a *api) uiConfirm(ctx context.Context, req *protocol.Request) (any, error) {
	var p protocol.UIConfirmParams
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	level := protocol.LevelInfo
	if p.Destructive {
		level = protocol.LevelWarn
	}
	ok, err := a.in.ask(ctx, Event{
		Level:   level,
		Title:   protocol.SanitizeLine(p.Title, protocol.MaxCellRunes),
		Message: protocol.SanitizeBlock(p.Message, 64<<10),
	})
	if err != nil {
		var perr *protocol.Error
		if errors.As(err, &perr) {
			return nil, perr
		}
		// Not answered: the plugin gets a "no" rather than an error.
		return protocol.UIConfirmResult{Confirmed: false}, nil
	}
	return protocol.UIConfirmResult{Confirmed: ok}, nil
}

// uiOpenURL emits an open-URL event. The network permission covering the
// URL was checked by Handle (protocol.URLHasPrefix refuses user info, dot
// segments and encoded separators).
func (a *api) uiOpenURL(raw string) (any, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, protocol.NewError(protocol.CodeInvalidParams, "only http and https URLs can be opened")
	}
	a.in.shared.emit(Event{
		Kind: EventOpenURL, Plugin: a.in.name, URL: u.String(),
		Message: protocol.SanitizeLine(u.String(), protocol.MaxFieldRunes),
	})
	return nil, nil
}

func (a *api) clipboard(req *protocol.Request) (any, error) {
	var p protocol.ClipboardWriteParams
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	if len(p.Text) > MaxClipboardBytes {
		return nil, protocol.Errorf(protocol.CodeLimitExceeded, "clipboard text larger than %d bytes", MaxClipboardBytes).
			WithData(protocol.ErrorData{Limit: MaxClipboardBytes})
	}
	a.in.shared.emit(Event{
		Kind: EventClipboard, Plugin: a.in.name, Text: protocol.SanitizeBlock(p.Text, MaxClipboardBytes),
	})
	return nil, nil
}

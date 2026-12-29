package action

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/theo-mrn/vigie/internal/core/audit"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/version"
)

// Guard is the guard-rail policy of one kubeconfig context (§7.5).
type Guard struct {
	ReadOnly  bool // write actions are blocked
	Protected bool // retype the name to confirm; no destructive bulk action
}

// GuardFromPolicy adapts a context policy in the engine's shape (the one
// config.Live.ContextPolicy returns) to ExecutorOptions.Guard.
func GuardFromPolicy(policy func(contextName string) (labels map[string]string, protected, readOnly bool)) func(context string) Guard {
	if policy == nil {
		return nil
	}
	return func(contextName string) Guard {
		_, protected, readOnly := policy(contextName)
		return Guard{ReadOnly: readOnly, Protected: protected}
	}
}

// DefaultPreviewTimeout bounds Action.Preview when ExecutorOptions leaves
// PreviewTimeout at zero.
const DefaultPreviewTimeout = 25 * time.Second

// ExecutorOptions configures NewExecutor. Every field is optional.
type ExecutorOptions struct {
	// Guard returns the policy of a context. nil = no context is read-only
	// or protected.
	Guard func(context string) Guard
	// GlobalReadOnly blocks every write action (--readonly).
	GlobalReadOnly bool
	// Audit records write actions. nil = no audit (tests only).
	Audit audit.Logger
	// Session resolves the cluster and Kubernetes user of a context, for the
	// audit log. nil = left empty.
	Session func(context string) (cluster, k8sUser string)
	// Clock is used for audit timestamps and durations. nil = time.Now.
	Clock func() time.Time
	// PreviewTimeout bounds Action.Preview. 0 = DefaultPreviewTimeout.
	PreviewTimeout time.Duration
}

// Executor errors. Use errors.Is.
var (
	ErrUnknownAction = errors.New("unknown action")
	ErrNotApplicable = errors.New("action does not apply to this kind")
	ErrInvalidTarget = errors.New("invalid target")
	// ErrBlocked: guard rails (read-only, protected context) refuse the plan.
	ErrBlocked = errors.New("blocked by guard rails")
	// ErrStalePlan: the plan handed back asks for a weaker confirmation than
	// the current policy requires (tampered UI, or the policy changed since
	// Plan). Plan again and confirm again.
	ErrStalePlan = errors.New("plan is stale: confirmation requirements changed")
	// ErrAudit: the action ran (check the other joined error for its own
	// outcome) but its audit entry could not be written.
	ErrAudit = errors.New("audit log write failed")
	// ErrPanic: the action's code panicked; the panic was contained.
	ErrPanic = errors.New("action panicked")
)

// Messages put in Plan.Blocked.
const (
	BlockedReadOnly        = "read-only mode: write actions are disabled"
	BlockedContextReadOnly = "this context is read-only: write actions are disabled"
	BlockedBulkProtected   = "bulk destructive actions are disabled on protected contexts"
)

type executor struct {
	reg  Registry
	opts ExecutorOptions
}

// NewExecutor returns the single write path over reg. Plan never writes;
// Execute re-validates the plan from scratch (it never trusts what the UI
// hands back), runs it and audits every write action, including the
// continuations (Result.Then) it returns. The executor is stateless and safe
// for concurrent use.
//
// Guard rails: an action that Writes or is Destructive counts as a write.
// Writes are blocked in read-only mode (global or per context); destructive
// actions on several objects are blocked on protected contexts. Writes need
// a y/n confirmation, or retyping the resource name on a protected context
// (the context name for a multi-selection).
func NewExecutor(reg Registry, opts ExecutorOptions) Executor {
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	if opts.PreviewTimeout <= 0 {
		opts.PreviewTimeout = DefaultPreviewTimeout
	}
	return &executor{reg: reg, opts: opts}
}

// decision is a validated target and the guard rails that apply to it.
type decision struct {
	action      Action
	desc        Descriptor
	target      Target // normalized copy (raw copy when validation failed)
	writes      bool
	confirm     ConfirmMode
	confirmText string
	blocked     string
}

// evaluate resolves the action and recomputes everything from the registry
// and the current policy. On a validation error, desc and writes are still
// set when the action exists, so that the refusal can be audited.
func (e *executor) evaluate(id string, t Target) (decision, error) {
	a, ok := e.reg.Get(id)
	if !ok || a == nil {
		return decision{target: cloneTarget(t)}, fmt.Errorf("%w %q", ErrUnknownAction, id)
	}
	d := a.Descriptor()
	d.ID = id
	dec := decision{action: a, desc: d, target: cloneTarget(t), writes: d.Writes || d.Destructive}
	nt, err := normalizeTarget(a, d, t)
	if err != nil {
		return dec, err
	}
	dec.target = nt

	var g Guard
	if e.opts.Guard != nil {
		g = e.opts.Guard(nt.Context)
	}
	switch {
	case (dec.writes || d.WriteIntent) && e.opts.GlobalReadOnly:
		dec.blocked = BlockedReadOnly
	case (dec.writes || d.WriteIntent) && g.ReadOnly:
		dec.blocked = BlockedContextReadOnly
	case g.Protected && d.Destructive && len(nt.Refs) > 1:
		dec.blocked = BlockedBulkProtected
	}
	switch {
	case !dec.writes:
		dec.confirm = ConfirmNone
	case g.Protected:
		dec.confirm = ConfirmTypeName
		dec.confirmText = nt.Refs[0].Name
		if len(nt.Refs) > 1 {
			dec.confirmText = nt.Context
		}
	default:
		dec.confirm = ConfirmYesNo
	}
	return dec, nil
}

// normalizeTarget validates t against the action and returns a copy with
// ref kinds and parameter defaults filled in.
func normalizeTarget(a Action, d Descriptor, t Target) (Target, error) {
	if t.Context == "" {
		return Target{}, fmt.Errorf("%w: no context", ErrInvalidTarget)
	}
	if !a.Applies(t.Kind) {
		return Target{}, fmt.Errorf("%w: %s on %q", ErrNotApplicable, d.ID, t.Kind.ID())
	}
	if len(t.Refs) == 0 {
		return Target{}, fmt.Errorf("%w: no object selected", ErrInvalidTarget)
	}
	if len(t.Refs) > 1 && !d.Multi {
		return Target{}, fmt.Errorf("%w: %s does not support a multi-selection (%d objects)", ErrInvalidTarget, d.ID, len(t.Refs))
	}
	kindID := t.Kind.ID()
	refs := make([]resource.Ref, len(t.Refs))
	for i, r := range t.Refs {
		if r.Kind == "" {
			r.Kind = kindID
		}
		switch {
		case r.Name == "":
			return Target{}, fmt.Errorf("%w: object %d has no name", ErrInvalidTarget, i)
		case r.Kind != kindID:
			return Target{}, fmt.Errorf("%w: object %s is not a %s", ErrInvalidTarget, r, kindID)
		case t.Kind.Namespaced && r.Namespace == "":
			return Target{}, fmt.Errorf("%w: object %s has no namespace", ErrInvalidTarget, r)
		}
		refs[i] = r
	}
	var params map[string]string
	declared := make(map[string]bool, len(d.Params))
	for _, p := range d.Params {
		declared[p.Name] = true
		v := t.Params[p.Name]
		if v == "" {
			v = p.Default
		}
		if v == "" && !p.Optional {
			return Target{}, fmt.Errorf("%w: missing parameter %q", ErrInvalidTarget, p.Name)
		}
		if params == nil {
			params = make(map[string]string, len(d.Params))
		}
		params[p.Name] = v
	}
	for _, name := range slices.Sorted(maps.Keys(t.Params)) {
		if !declared[name] {
			return Target{}, fmt.Errorf("%w: unknown parameter %q for %s", ErrInvalidTarget, name, d.ID)
		}
	}
	return Target{Context: t.Context, Kind: t.Kind, Refs: refs, Params: params}, nil
}

func cloneTarget(t Target) Target {
	t.Refs = slices.Clone(t.Refs)
	t.Params = maps.Clone(t.Params)
	t.Kind.Aliases = slices.Clone(t.Kind.Aliases)
	t.Kind.Verbs = slices.Clone(t.Kind.Verbs)
	return t
}

// Plan validates the target, computes the guard rails and, unless the plan
// is blocked, the preview (bounded by PreviewTimeout). It never writes and
// never audits.
func (e *executor) Plan(ctx context.Context, actionID string, t Target) (Plan, error) {
	dec, err := e.evaluate(actionID, t)
	if err != nil {
		return Plan{}, fmt.Errorf("plan %s: %w", actionID, err)
	}
	p := Plan{
		Action:      dec.desc,
		Target:      dec.target,
		Confirm:     dec.confirm,
		ConfirmText: dec.confirmText,
		Blocked:     dec.blocked,
	}
	if p.Blocked != "" {
		return p, nil
	}
	pctx, cancel := context.WithTimeout(ctx, e.opts.PreviewTimeout)
	defer cancel()
	preview, err := safePreview(pctx, dec.action, cloneTarget(dec.target))
	if err != nil {
		return Plan{}, fmt.Errorf("preview %s: %w", actionID, err)
	}
	p.Preview = preview
	return p, nil
}

// Execute re-validates p from scratch (action looked up again by ID, target
// re-validated, guard rails recomputed from the current policy), refuses it
// if it is blocked or asks for a weaker confirmation than now required, then
// runs it. Write actions are audited whatever the outcome, refusals
// included. Result.Then is wrapped so that the continuation is re-checked
// and audited too; Result.Next is returned with its guard rails filled in
// and must go through Execute again.
func (e *executor) Execute(ctx context.Context, p Plan) (Result, error) {
	start := e.opts.Clock()
	id := p.Action.ID
	dec, err := e.evaluate(id, p.Target)
	if err != nil {
		if dec.action != nil && dec.audited() {
			if aerr := e.record(ctx, dec, audit.PhaseRun, audit.ResultBlocked, err, start); aerr != nil {
				err = errors.Join(err, fmt.Errorf("%w: %w", ErrAudit, aerr))
			}
		}
		return Result{}, fmt.Errorf("execute %s: %w", id, err)
	}

	var refusal error
	switch {
	case dec.blocked != "":
		refusal = fmt.Errorf("%w: %s", ErrBlocked, dec.blocked)
	case p.Blocked != "":
		refusal = fmt.Errorf("%w: %s", ErrBlocked, p.Blocked)
	case p.Confirm < dec.confirm || (dec.confirm == ConfirmTypeName && p.ConfirmText != dec.confirmText):
		refusal = ErrStalePlan
	}
	if refusal != nil {
		if dec.audited() {
			if aerr := e.record(ctx, dec, audit.PhaseRun, audit.ResultBlocked, refusal, start); aerr != nil {
				refusal = errors.Join(refusal, fmt.Errorf("%w: %w", ErrAudit, aerr))
			}
		}
		return Result{}, fmt.Errorf("execute %s: %w", id, refusal)
	}

	var res Result
	var runErr error
	if err := ctx.Err(); err != nil {
		runErr = err
	} else {
		res, runErr = safeRun(ctx, dec.action, cloneTarget(dec.target), p.Preview.Token)
	}
	return e.finish(ctx, dec, audit.PhaseRun, start, res, runErr)
}

// finish audits a write action's outcome and wraps its result.
func (e *executor) finish(ctx context.Context, dec decision, phase audit.Phase, start time.Time, res Result, runErr error) (Result, error) {
	var auditErr error
	if dec.audited() {
		auditErr = e.record(ctx, dec, phase, outcome(runErr), runErr, start)
	}
	res = e.wrap(dec, res)
	var errs []error
	if runErr != nil {
		errs = append(errs, fmt.Errorf("%s: %w", dec.desc.ID, runErr))
	}
	if auditErr != nil {
		errs = append(errs, fmt.Errorf("%w: %w", ErrAudit, auditErr))
	}
	return res, errors.Join(errs...)
}

// wrap routes the continuation through the executor and fills in the guard
// rails of a follow-up plan.
func (e *executor) wrap(dec decision, res Result) Result {
	if then := res.Then; then != nil {
		res.Then = func(ctx context.Context, termErr error) (Result, error) {
			return e.then(ctx, dec, then, termErr)
		}
	}
	if res.Next != nil {
		next := e.prepareNext(*res.Next)
		res.Next = &next
	}
	return res
}

// then runs a continuation after re-checking the guard rails (the policy
// may have changed while the terminal command ran) and audits it.
func (e *executor) then(ctx context.Context, prev decision, then func(context.Context, error) (Result, error), termErr error) (Result, error) {
	start := e.opts.Clock()
	dec, err := e.evaluate(prev.desc.ID, prev.target)
	if err == nil && dec.blocked != "" {
		err = fmt.Errorf("%w: %s", ErrBlocked, dec.blocked)
	}
	if err != nil {
		if dec.action == nil {
			dec = prev // unregistered meanwhile: audit under the original identity
		}
		if dec.audited() {
			if aerr := e.record(ctx, dec, audit.PhaseThen, audit.ResultBlocked, err, start); aerr != nil {
				err = errors.Join(err, fmt.Errorf("%w: %w", ErrAudit, aerr))
			}
		}
		return Result{}, fmt.Errorf("continue %s: %w", prev.desc.ID, err)
	}
	var res Result
	var runErr error
	if err := ctx.Err(); err != nil {
		runErr = err
	} else {
		res, runErr = safeThen(ctx, then, termErr)
	}
	return e.finish(ctx, dec, audit.PhaseThen, start, res, runErr)
}

// prepareNext fills a follow-up plan's guard rails from the current policy,
// keeping the preview the action produced (its diff) and any stronger
// confirmation or block the action itself asked for. Execute re-validates
// it anyway.
func (e *executor) prepareNext(n Plan) Plan {
	dec, err := e.evaluate(n.Action.ID, n.Target)
	if err != nil {
		n.Blocked = err.Error()
		return n
	}
	out := Plan{
		Action:      dec.desc,
		Target:      dec.target,
		Preview:     n.Preview,
		Confirm:     dec.confirm,
		ConfirmText: dec.confirmText,
		Blocked:     dec.blocked,
	}
	if out.Blocked == "" {
		out.Blocked = n.Blocked
	}
	if n.Confirm > out.Confirm {
		out.Confirm, out.ConfirmText = n.Confirm, n.ConfirmText
	}
	return out
}

func outcome(err error) audit.Result {
	switch {
	case err == nil:
		return audit.ResultOK
	case errors.Is(err, context.Canceled):
		return audit.ResultCancelled
	default:
		return audit.ResultError
	}
}

// record writes one audit entry. It never inherits ctx's cancellation: a
// cancelled action must still be recorded.
func (e *executor) record(ctx context.Context, dec decision, phase audit.Phase, result audit.Result, err error, start time.Time) error {
	if e.opts.Audit == nil {
		return nil
	}
	var cluster, user string
	if e.opts.Session != nil {
		cluster, user = e.opts.Session(dec.target.Context)
	}
	entry := audit.Entry{
		Time:       start.UTC(),
		K8sUser:    user,
		Context:    dec.target.Context,
		Cluster:    cluster,
		ActionID:   dec.desc.ID,
		Title:      dec.desc.Title,
		Source:     contrib.Source(dec.desc.Source.String()),
		Phase:      phase,
		Targets:    slices.Clone(dec.target.Refs),
		Params:     audit.RedactParams(dec.target.Params, nil),
		Result:     result,
		DurationMS: e.opts.Clock().Sub(start).Milliseconds(),
		Version:    version.Version,
	}
	if entry.Targets == nil {
		entry.Targets = []resource.Ref{}
	}
	if err != nil {
		entry.Error = err.Error()
	}
	if err := e.opts.Audit.Record(context.WithoutCancel(ctx), entry); err != nil {
		return fmt.Errorf("record %s: %w", dec.desc.ID, err)
	}
	return nil
}

// safePreview, safeRun and safeThen contain panics from action code
// (built-in or plugin) so that they never crash the UI.
func safePreview(ctx context.Context, a Action, t Target) (p Preview, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = panicError(r)
		}
	}()
	return a.Preview(ctx, t)
}

func safeRun(ctx context.Context, a Action, t Target, token string) (r Result, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = panicError(p)
		}
	}()
	if pr, ok := a.(PreviewedRunner); ok && token != "" {
		return pr.RunPreviewed(ctx, t, token)
	}
	return a.Run(ctx, t)
}

func safeThen(ctx context.Context, then func(context.Context, error) (Result, error), termErr error) (r Result, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = panicError(p)
		}
	}()
	return then(ctx, termErr)
}

func panicError(v any) error { return fmt.Errorf("%w: %v", ErrPanic, v) }

// audited reports whether the decision is recorded in the audit log: every
// write, plus read actions flagged Audit (copying a Secret value, §7.4).
func (d decision) audited() bool { return d.writes || d.desc.Audit }

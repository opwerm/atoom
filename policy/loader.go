package policy

import (
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/age"
	sourcev1alpha1 "atoom.id/source/gen/atoom/source/v1alpha1"
	"atoom.id/source/gen/atoom/source/v1alpha1/sourcev1alpha1connect"
)

// The defaults of Options.
const (
	// DefaultName is the name the bundle is read by through the source port (the file driver serves it from policy-bundle.jws, a file
	// name it keeps; the bytes are the plain bundle).
	DefaultName = "policy-bundle"
	// DefaultMinInterval is the least time between two reads of the source by Run.
	DefaultMinInterval = time.Second
	// DefaultPollEvery is how often Run reads a POLL source that gives no poll_after, and how often it reads a NOTIFY source while its
	// watch cannot be opened.
	DefaultPollEvery = 30 * time.Second
	// readTimeout bounds one call to the source.
	readTimeout = 10 * time.Second
)

// Options are what a host gives the loader. The document is the plain bundle its source serves (record 0052): a host names no keys,
// and trusts the document by who may write the source and which workload may read it.
type Options struct {
	// Source is the client of the source port that serves the bundle. Required.
	Source sourcev1alpha1connect.SourceServiceClient
	// Name is the name the bundle is read by; DefaultName when empty.
	Name string
	// Schema is the program's own schema, in the Cedar schema syntax: the entity types, actions and fields that it gives a decision. The
	// document then holds policies only, a schema in it is not used, and a policy that reads or tests a field that is not in this schema
	// is refused (CompileWith). Empty: the document brings the schema.
	Schema string
	// MinInterval is the least time between two reads by Run; DefaultMinInterval when zero.
	MinInterval time.Duration
	// PollEvery: see DefaultPollEvery; used when zero.
	PollEvery time.Duration
	// OnReload, when set, is told the outcome of the start and of every reload that is not Unchanged, for the host's audit record.
	OnReload func(Outcome)
}

// Result is what one pass of the loader did.
type Result int

// The results of a pass.
const (
	// Applied: a new set is in force.
	Applied Result = iota
	// Unchanged: the source has the version in force, or a document with the digest in force.
	Unchanged
	// Rejected: the document or the bundle was refused (ErrNotPlain, ErrTooLarge or a *Fault); the set in force stays.
	Rejected
	// Unavailable: the source could not be read; the set in force stays.
	Unavailable
)

func (r Result) String() string {
	switch r {
	case Applied:
		return "applied"
	case Unchanged:
		return "unchanged"
	case Rejected:
		return "rejected"
	case Unavailable:
		return "unavailable"
	}
	return "unknown"
}

// Outcome is the result of one pass, the digest of the set in force after it, and the error of a Rejected or Unavailable pass.
type Outcome struct {
	Result Result
	Digest string
	Err    error
}

// Loader keeps the set of one bundle in force, by the loading rules of record 0019.
type Loader struct {
	opts    Options
	current atomic.Pointer[Set]
	mu      sync.Mutex // one pass at a time
	version string     // the version label of the source for the set in force
	digest  [48]byte
	last    time.Time // the time of the last read by Run
	// pollAfter is the poll_after of the last answer of a POLL source.
	pollAfter time.Duration
	// The last document that was refused, when it was reported, and why; zero after a good pass. mu guards them.
	refused    [48]byte
	refusedAt  time.Time
	refusedWhy error
	behind     atomic.Pointer[behind] // nil while the set in force is the one that the source serves
	now        func() time.Time       // the clock of ReloadIfDue; a test sets it

	// due guards the four below, for ReloadIfDue. It is never held across a read.
	due     sync.Mutex
	tried   time.Time     // when the last pass began
	checked time.Time     // when the last pass that was Applied or Unchanged began
	after   time.Duration // pollAfter, as of the last pass
	running *flight       // the pass of ReloadIfDue that runs now, or nil
}

// flight is one pass that several callers wait for.
type flight struct {
	done chan struct{} // closed when out is there
	out  Outcome
}

type behind struct {
	since time.Time
	why   error
}

// New reads and compiles the bundle once: the cold start. It returns an error, and no loader, when there is no valid set: a host does
// not start without one. The error names the document once, by its name in the source, for a failed read as for a refused document,
// and says nothing of its content beyond what the refusal itself says.
func New(ctx context.Context, opts Options) (*Loader, error) {
	if opts.Source == nil {
		return nil, errors.New("policy: Options.Source is required")
	}
	if opts.Name == "" {
		opts.Name = DefaultName
	}
	if opts.MinInterval <= 0 {
		opts.MinInterval = DefaultMinInterval
	}
	if opts.PollEvery <= 0 {
		opts.PollEvery = DefaultPollEvery
	}
	if opts.Schema != "" {
		if _, err := resolveSchema(opts.Schema); err != nil {
			return nil, fmt.Errorf("policy: Options.Schema: %w", err)
		}
	}
	l := &Loader{opts: opts, now: time.Now}
	switch out := l.Reload(ctx); out.Result {
	case Applied:
		return l, nil
	case Rejected:
		return nil, fmt.Errorf("policy: no valid policy set at start: the document %q: %w", opts.Name, out.Err)
	default:
		// The error of a read names the document itself.
		return nil, fmt.Errorf("policy: no valid policy set at start: %w", out.Err)
	}
}

// Current is the set in force. It is never nil after New.
func (l *Loader) Current() *Set { return l.current.Load() }

// Behind says since when the set in force is an older one because the source could not be read or its document was refused, and the
// last reason. The time is zero while the set is the one that the source serves. It is for an alert: OnReload alone does not say when a
// refused document was put back to the one in force. It does not wait for a pass. The reason names an id or a field of the document, never a value of a request.
func (l *Loader) Behind() (since time.Time, why error) {
	if b := l.behind.Load(); b != nil {
		return b.since, b.why
	}
	return time.Time{}, nil
}

// Decide decides r with the set in force (Set.Decide). It does no I/O.
func (l *Loader) Decide(r Request) (Decision, error) { return l.Current().Decide(r) }

// Reload is one pass: read the source with the version label in force, read the document, compile, and swap the set in, or keep the set
// in force. There is no seq floor (record 0052): a document with the digest in force is the same, and any other valid document replaces
// the set, an earlier one included. It is safe to call at any time; Run calls it.
func (l *Loader) Reload(ctx context.Context) Outcome { return l.reload(ctx, false) }

// reload is Reload. With quiet, a document that was refused less than a poll time ago is not compiled and not reported again.
func (l *Loader) reload(ctx context.Context, quiet bool) Outcome {
	l.mu.Lock()
	defer l.mu.Unlock()
	began := l.now()
	out, repeat := l.pass(ctx, quiet)
	if out.Result == Applied || out.Result == Unchanged {
		l.refusedWhy = nil
	}
	l.due.Lock()
	l.tried, l.after = began, l.pollAfter
	if out.Result == Applied || out.Result == Unchanged {
		l.checked = began
	}
	l.due.Unlock()
	if cur := l.current.Load(); cur != nil {
		out.Digest = cur.Digest()
	}
	switch out.Result {
	case Rejected, Unavailable:
		since, _ := l.Behind()
		if since.IsZero() {
			since = time.Now()
		}
		l.behind.Store(&behind{since, out.Err})
	default:
		l.behind.Store(nil)
	}
	if out.Result != Unchanged && !repeat && l.opts.OnReload != nil {
		l.opts.OnReload(out)
	}
	return out
}

// ReloadIfDue makes one pass (Reload) when the last check that succeeded is older than the time between two polls (the source's
// poll_after, else PollEvery), and says whether there was one. A host whose process can stand still, such as an AWS Lambda function,
// calls it at the start of each invocation, before it decides: the timer of Run does not advance while the process is frozen, and Decide
// does no I/O, so it cannot do this itself. The age is that of package age, by the longer of the monotonic and the wall clock.
//
// A document that was refused is read again at each call that is due, so that a changed one is taken at once; the same one is compiled
// and reported (OnReload) once in the time between two polls.
//
// Callers of one moment share one pass, bounded in time as every pass is; a caller whose ctx ends leaves it with Unavailable. A pass
// that fails keeps the set in force, as Reload does, and the next one is made at the earliest MinInterval later.
func (l *Loader) ReloadIfDue(ctx context.Context) (Outcome, bool) {
	l.due.Lock()
	f := l.running
	if f == nil {
		every := l.opts.PollEvery
		if l.after > 0 {
			every = l.after
		}
		now := l.now()
		if age.Of(now, l.checked) <= max(every, l.opts.MinInterval) || age.Of(now, l.tried) < l.opts.MinInterval {
			l.due.Unlock()
			return Outcome{}, false
		}
		f = &flight{done: make(chan struct{})}
		l.running = f
		// The pass is every waiting caller's, so the end of one caller's context does not end it; pass bounds it.
		go func(ctx context.Context) {
			f.out = l.reload(ctx, true)
			l.due.Lock()
			l.running = nil
			l.due.Unlock()
			close(f.done)
		}(context.WithoutCancel(ctx))
	}
	l.due.Unlock()
	select {
	case <-f.done:
		return f.out, true
	case <-ctx.Done():
		return Outcome{Result: Unavailable, Digest: l.Current().Digest(), Err: ctx.Err()}, true
	}
}

// pass is one read and what it brought. repeat says that it was the document of the last refusal, told less than a poll time ago, and
// that it was not compiled again; only a quiet pass answers so.
func (l *Loader) pass(ctx context.Context, quiet bool) (out Outcome, repeat bool) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	resp, err := l.opts.Source.Read(ctx, connect.NewRequest(&sourcev1alpha1.ReadRequest{Name: l.opts.Name, IfNoneMatch: l.version}))
	if err != nil {
		return Outcome{Result: Unavailable, Err: fmt.Errorf("policy: read %q: %w", l.opts.Name, err)}, false
	}
	m := resp.Msg
	if pa := m.GetPollAfter(); pa != nil {
		l.pollAfter = pa.AsDuration()
	}
	cur := l.current.Load()
	if m.GetUnchanged() && cur != nil {
		return Outcome{Result: Unchanged}, false
	}
	if m.GetUnchanged() {
		return Outcome{Result: Unavailable, Err: fmt.Errorf("policy: read %q: the source answered unchanged with nothing in force", l.opts.Name)}, false
	}
	doc := m.GetData()
	sum := sha512.Sum384(doc)
	every := l.opts.PollEvery
	if l.pollAfter > 0 {
		every = l.pollAfter
	}
	now := l.now()
	if quiet && l.refusedWhy != nil && sum == l.refused && age.Of(now, l.refusedAt) < every {
		return Outcome{Result: Rejected, Err: l.refusedWhy}, true
	}
	refuse := func(err error) (Outcome, bool) {
		l.refused, l.refusedAt, l.refusedWhy = sum, now, err
		return Outcome{Result: Rejected, Err: err}, false
	}
	digest, err := readDocument(doc)
	if err != nil {
		return refuse(err)
	}
	if cur != nil && digest == l.digest {
		l.version = m.GetVersion()
		return Outcome{Result: Unchanged}, false
	}
	set, err := compileDocument(doc, digest, l.opts.Schema)
	if err != nil {
		return refuse(err)
	}
	l.current.Store(set)
	l.version, l.digest = m.GetVersion(), digest
	return Outcome{Result: Applied}, false
}

// Run keeps the set current until ctx ends, as the source says it can: NOTIFY, a watch of the name, and a read after each message;
// POLL, a read after poll_after; NONE, nothing (a Lambda layer does not change), and Run returns at once. Two reads are at least
// MinInterval apart. A failed read or a refused document keeps the set in force.
func (l *Loader) Run(ctx context.Context) error {
	caps, err := l.opts.Source.Capabilities(ctx, connect.NewRequest(&sourcev1alpha1.CapabilitiesRequest{}))
	if err != nil {
		return fmt.Errorf("policy: the capabilities of the source: %w", err)
	}
	switch caps.Msg.GetWatch() {
	case sourcev1alpha1.Watch_NONE:
		return nil
	case sourcev1alpha1.Watch_NOTIFY:
		return l.runWatch(ctx)
	default:
		return l.runPoll(ctx)
	}
}

// throttled waits until MinInterval has passed since the last read, then reads. It returns false when ctx ended.
func (l *Loader) throttled(ctx context.Context) bool {
	if wait := time.Until(l.last.Add(l.opts.MinInterval)); wait > 0 {
		if !sleep(ctx, wait) {
			return false
		}
	}
	l.last = time.Now()
	l.Reload(ctx)
	return ctx.Err() == nil
}

func (l *Loader) runPoll(ctx context.Context) error {
	for {
		wait := l.opts.PollEvery
		if d := l.pollAfterHeld(); d > 0 {
			wait = d
		}
		if !sleep(ctx, max(wait, l.opts.MinInterval)) || !l.throttled(ctx) {
			return nil
		}
	}
}

func (l *Loader) runWatch(ctx context.Context) error {
	for ctx.Err() == nil {
		stream, err := l.opts.Source.Watch(ctx, connect.NewRequest(&sourcev1alpha1.SourceWatchRequest{Name: l.opts.Name}))
		if err != nil {
			// The watch cannot be opened: read on a timer until it can.
			if !sleep(ctx, l.opts.PollEvery) || !l.throttled(ctx) {
				return nil
			}
			continue
		}
		// A change may have come between the last read and the opening of the watch.
		if !l.throttled(ctx) {
			_ = stream.Close()
			return nil
		}
		for stream.Receive() {
			if !l.throttled(ctx) {
				_ = stream.Close()
				return nil
			}
		}
		_ = stream.Close()
		if !sleep(ctx, l.opts.MinInterval) {
			return nil
		}
	}
	return nil
}

func (l *Loader) pollAfterHeld() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pollAfter
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

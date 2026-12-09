package agenttool

import (
	"context"
	"encoding/json"
	"time"
)

// BackgroundNS is the namespace of a [Background] record.
const BackgroundNS = "agenttool.background"

// The phases of a [Background] record.
const (
	// BackgroundStarted is written once the work the call started is
	// running, before the call returns.
	BackgroundStarted = "started"
	// BackgroundEnded is written once that work has ended, however it
	// ended: on its own, stopped, cancelled, or lost with the process
	// that ran it.
	BackgroundEnded = "ended"
)

// Background is the record of work a tool call started that goes on
// after the call returns: a process left running, a sub-agent run in
// the background, a remote job. The call's result says only that the
// work started, so its row in a client reads as done; the record is
// what says the work is still in motion. A tool writes one with phase
// [BackgroundStarted] while its call runs, and one with phase
// [BackgroundEnded] when the work ends, by any path, a quiet one (a
// stop, a cancel, the session closing) included: a client shows a call
// whose last record is started as running, and only an ended record
// ends it. Both are written with [WriteRecord] under the call's own
// context, the ended one from wherever the work ends with the call put
// back on it ([WithCall]), so the recorder files both beside the call.
//
// A host that finds started records with no ended one when it resumes a
// session, the work lost with the process that ran it, writes the ended
// record for each, with a Reason that says so.
type Background struct {
	// Phase is [BackgroundStarted] or [BackgroundEnded].
	Phase string `json:"phase"`
	// Kind names the work, for a reader: "process", "agent", "job".
	Kind string `json:"kind,omitempty"`
	// ID is the work's own handle, the one the tool's other calls take
	// (a process id the background tool gives, a job id), "" for none.
	ID string `json:"id,omitempty"`
	// At is when the phase began: when the work started, or ended.
	At time.Time `json:"at"`
	// Reason says how the work ended, on an ended record: "exited 0",
	// "stopped", "cancelled", "session closed". "" on a started one.
	Reason string `json:"reason,omitempty"`
	// Ref is what the producer needs to find the work again, or end it,
	// after the process that ran it ended: a process group, a job id. It
	// is opaque to everyone but the producer, which reads it back in
	// [TaskResumer.ResumeTask]. Only a started record carries it; a
	// producer that learns it after starting writes the started record
	// again with it ([SetTaskRef]), and a reader takes the latest.
	Ref json.RawMessage `json:"ref,omitempty"`
	// Consent says who allowed the work's events to start runs (RFC
	// 0002, Part III): [ConsentConfig], [ConsentPerson] or a
	// [ConsentRule]. "" is none: its events wait for a run something
	// else starts. Only a started record carries it; a task's late
	// result may start a run whatever it says.
	Consent string `json:"consent,omitempty"`
	// Source says what a watched source is, for a reader: the MCP server
	// and event type it polls, say. Only a started record of kind
	// [BackgroundKindSource] carries it.
	Source string `json:"source,omitempty"`
}

// RecordNS implements [Recordable].
func (Background) RecordNS() string { return BackgroundNS }

// BackgroundStart writes the started record of work a call started, now,
// through the recorder on ctx: the call's context, whose call the
// recorder files it beside. It is a no-op returning nil when no
// recorder is installed.
//
// The record carries the consent on ctx ([ConsentFrom]).
func BackgroundStart(ctx context.Context, kind, id string) error {
	return WriteRecord(ctx, Background{Phase: BackgroundStarted, Kind: kind, ID: id, At: time.Now().UTC(), Consent: ConsentFrom(ctx)})
}

// BackgroundEnd writes the ended record of work a call started, with
// the reason it ended, through the recorder on ctx. ctx must carry the
// call the work was started by ([WithCall]) and the recorder, as the
// call's context did; work that ends after its call returned keeps
// both, detached from the call's cancellation
// (context.WithoutCancel), to write it.
func BackgroundEnd(ctx context.Context, kind, id, reason string) error {
	return WriteRecord(ctx, Background{Phase: BackgroundEnded, Kind: kind, ID: id, At: time.Now().UTC(), Reason: reason})
}

// BackgroundKindSource is the Kind of the [Background] records of a
// watched source (RFC 0002, A source's records). They are the
// session's, beside no call.
//
// Experimental: agenttool RFC 0002.
const BackgroundKindSource = "source"

// The consents a started record carries (RFC 0002, Part III, Consent is
// declared). A rule's is [ConsentRule].
//
// Experimental: agenttool RFC 0002.
const (
	// ConsentConfig is the user's configuration naming a watched source.
	ConsentConfig = "config"
	// ConsentPerson is a person's approval of the call.
	ConsentPerson = "person"
)

// consentRulePrefix begins a rule's consent.
const consentRulePrefix = "rule:"

// ConsentRule is the consent of a rule of the user's that allowed the
// call, named by the rule's source ("rule:user", "rule:session").
//
// Experimental: agenttool RFC 0002.
func ConsentRule(source string) string { return consentRulePrefix + source }

// consentKey is the context key of the consent.
type consentKey struct{}

// ContextWithConsent returns ctx carrying consent, the call's consent for
// its events to start runs, which the harness decides before the call
// runs. [BackgroundStart], [LocalTasks.Start] and [SetTaskRef] write it
// into the started record; a harness resuming a task puts the record's
// back on the context it resumes it under.
//
// Experimental: agenttool RFC 0002.
func ContextWithConsent(ctx context.Context, consent string) context.Context {
	return context.WithValue(ctx, consentKey{}, consent)
}

// ConsentFrom returns the consent on ctx, "" for none.
//
// Experimental: agenttool RFC 0002.
func ConsentFrom(ctx context.Context) string {
	c, _ := ctx.Value(consentKey{}).(string)
	return c
}

// SourceStart writes the started record of a watched source, now,
// through the recorder on ctx, which the harness gives the session's
// own and no call: id is the source's, stable across restarts, source
// what a reader is shown, and consent who allowed its events to start
// runs. The harness writes it before the source's first event, once per
// watch. It is a no-op returning nil when no recorder is installed.
//
// Experimental: agenttool RFC 0002.
func SourceStart(ctx context.Context, id, source, consent string) error {
	return WriteRecord(ctx, Background{Phase: BackgroundStarted, Kind: BackgroundKindSource, ID: id, At: time.Now().UTC(), Source: source, Consent: consent})
}

// SourceEnd writes the ended record of the watched source id, with the
// reason its watch stopped ("stopped", "session closed", "failed: ...",
// "lost: the session restarted"), through the recorder on ctx.
//
// Experimental: agenttool RFC 0002.
func SourceEnd(ctx context.Context, id, reason string) error {
	return WriteRecord(ctx, Background{Phase: BackgroundEnded, Kind: BackgroundKindSource, ID: id, At: time.Now().UTC(), Reason: reason})
}

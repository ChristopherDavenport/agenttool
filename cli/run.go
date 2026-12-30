package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ChristopherDavenport/agenttool"
)

// The exit statuses of [Runner.Run]. They carry the contract's error
// convention through a shell, which shows a model the status as well as
// the output.
const (
	// ExitOK is a call that succeeded; its output is on stdout.
	ExitOK = 0
	// ExitFailed is the tool's error, written to stderr as the model
	// would see it in process, "Error: <message>". Invalid arguments
	// are the tool's to report, so they end here too: a tool from
	// [agenttool.New] validates them against its schema, and one from
	// [agenttool.NewFunc] checks only what its own function checks, as
	// in process, where mcpserver would validate them for it.
	ExitFailed = 1
	// ExitUsage is a call that did not run: a command line the program
	// did not understand, such as an unknown command or option, a flag
	// value of the wrong type or a JSON argument that is not an object,
	// or a call the program could not start, such as a --record file it
	// cannot open or a set [Commands] refuses.
	ExitUsage = 2
	// ExitNeedsAnswer is a call that asked a question no --answer
	// answered and nobody was there to ask. The tool was answered
	// [agenttool.ActionCancel], as the contract says a harness with
	// nobody to ask answers, and did what it does with that; stdout
	// holds the question as JSON, with the tool's output or error. A
	// caller that has the answer runs the call again, which is safe for
	// a tool that asks before it acts and repeats what was done for one
	// that does not.
	ExitNeedsAnswer = 3

	// ExitAnswerRefused is a call that was given an --answer that does
	// not answer its question: content the question did not ask for, a
	// member its form does not define, or a value its form refuses. The
	// tool was told the answer could not be given and ran on, so it may
	// have acted; stdout holds the question as JSON, with the refusal and
	// the tool's output or error. A caller runs the call again with an
	// answer that fits only once it has checked what the call did.
	ExitAnswerRefused = 4
)

// Runner runs one command line against a set of tools: one call of one
// tool, or the program's own help. The zero value of each stream is the
// process's own.
//
// The command line is the program's options, then the command, then
// the command's flags, then at most one JSON argument:
//
//	program [--answer <reply>]... [--record <file>] [--out <dir>] <command> [--<param> <value>]... [<json> | -]
//
// The program's options come before the command, so that a tool's
// flags are named by its schema alone and no parameter is shadowed.
// --answer answers the questions the call asks, in order; --record
// appends every [agenttool.Record] the call writes to a file as JSON
// lines; --out is where files the output carries are written. The
// commands help and schema print a command's usage and its JSON
// Schema, and facts what a command line would touch without running
// it; see [Runner.Facts].
//
// Run is one call, so it closes nothing: the program that built the
// tools closes them when Run returns, with [agenttool.Set.Close].
type Runner struct {
	// Name is the program's name, as usage and errors print it.
	Name  string
	Tools agenttool.Set
	// Ask answers a question no --answer answered: [Prompt] for a
	// person at a terminal. Nil, the question is answered
	// [agenttool.ActionCancel] and the call ends with [ExitNeedsAnswer]
	// and the question on stdout, for the caller to run again with the
	// answer, which is what a model calling through a shell can do. A
	// run again is a second call, so the protocol suits a tool that asks
	// before it acts.
	// A program run by people and models alike sets it only when it
	// knows a person is there, since a terminal does not say who is
	// at it.
	Ask agenttool.Elicitor

	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// Run runs args, the command line without the program's name, and
// returns the exit status. ctx is the call's: cancelling it, as
// signal.NotifyContext does on an interrupt, is the interrupt the tool
// receives.
func (r Runner) Run(ctx context.Context, args []string) int {
	r = r.streams()
	cmds, err := Commands(r.Tools)
	if err != nil {
		fmt.Fprintln(r.Stderr, err)
		return ExitUsage
	}

	opts, rest, err := r.options(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			r.help(r.Stdout, cmds)
			return ExitOK
		}
		return r.usage(err.Error())
	}
	if len(rest) == 0 {
		r.help(r.Stderr, cmds)
		return ExitUsage
	}

	switch name := rest[0]; name {
	case "help", "schema":
		return r.own(name, rest[1:], cmds)
	case "facts":
		return r.facts(ctx, rest[1:], cmds)
	}
	c, ok := find(cmds, rest[0])
	if !ok {
		return r.usage(fmt.Sprintf("unknown command %q", rest[0]))
	}
	tool, _ := r.Tools.Lookup(c.Name)
	callArgs, help, err := r.parse(c, rest[1:])
	switch {
	case help:
		var b strings.Builder
		writeCommand(&b, r.Name, c)
		io.WriteString(r.Stdout, b.String())
		return ExitOK
	case err != nil:
		return r.usage(c.Name + ": " + err.Error())
	}
	return r.call(ctx, tool, callArgs, opts.answers, opts.record, opts.out)
}

// streams returns r with each stream it leaves nil the process's own.
func (r Runner) streams() Runner {
	if r.Stdin == nil {
		r.Stdin = os.Stdin
	}
	if r.Stdout == nil {
		r.Stdout = os.Stdout
	}
	if r.Stderr == nil {
		r.Stderr = os.Stderr
	}
	return r
}

// programOptions are the options a command line gives before its
// command.
type programOptions struct {
	answers     answerList
	record, out string
}

// options reads the program's options from the front of args and
// returns them with the rest of the line, the command first.
func (r Runner) options(args []string) (programOptions, []string, error) {
	fs := flag.NewFlagSet(r.Name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts programOptions
	fs.Var(&opts.answers, "answer", "")
	fs.StringVar(&opts.record, "record", "", "")
	fs.StringVar(&opts.out, "out", "", "")
	if err := fs.Parse(args); err != nil {
		return programOptions{}, nil, err
	}
	return opts, fs.Args(), nil
}

// Facts answers what the command line args would touch, without running
// it: the line the program would run, its options, its command and the
// command's flags and JSON argument, read as [Runner.Run] reads them,
// and the tool asked [agenttool.FactsOf] and [agenttool.ReplayOf] about
// the call. It is the program's facts command, which Run runs for
// `program facts <command line>`, for a host that reaches the tools
// through a shell and decides a call on what it touches, as a host does
// in process and over MCP. It never runs the tool, and the options a
// call would use, --answer, --record and --out, are read and do nothing.
//
// Stdout holds one JSON object in the shape of an execution/facts
// answer, as mcpserver serves it:
//
//	{"facts": {"calls": [{"tool": "read", "args": {"path": ".env"}, "text": "read .env"}], "rewrite": {...}}, "replay": "unknown"}
//
// facts is the tool's claim, with calls null for the call itself and
// an empty list for a call that amounts to nothing the tool can state,
// and rewrite absent for none; hint is true when the facts are hints
// ([agenttool.Facts.Hint]), whose rewrite is never given. A tool that
// makes no claim has neither, and the status is [ExitOK]. A claim that
// failed has error in facts' place, the status [ExitFailed] and the
// error on stderr, as a call's error is: nothing can be said about the
// call, and a policy must not allow it. A claim whose arguments or
// rewrite are not JSON is one that failed. replay is "safe" or "unknown",
// the tool's answer for the call; "keyed" is "unknown", since a
// command line carries no idempotency key. A command line Run would
// not understand is [ExitUsage], with nothing on stdout.
func (r Runner) Facts(ctx context.Context, args []string) int {
	r = r.streams()
	cmds, err := Commands(r.Tools)
	if err != nil {
		fmt.Fprintln(r.Stderr, err)
		return ExitUsage
	}
	return r.facts(ctx, args, cmds)
}

func (r Runner) facts(ctx context.Context, args []string, cmds []Command) int {
	_, rest, err := r.options(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return r.usage("facts: --help asks for usage, not a call")
	case err != nil:
		return r.usage("facts: " + err.Error())
	case len(rest) == 0:
		return r.usage("facts takes a command line: facts <command> [--<param> <value>]... [<json> | -]")
	}
	c, ok := find(cmds, rest[0])
	if !ok {
		return r.usage(fmt.Sprintf("facts: unknown command %q", rest[0]))
	}
	tool, _ := r.Tools.Lookup(c.Name)
	callArgs, help, err := r.parse(c, rest[1:])
	switch {
	case help:
		return r.usage("facts: " + c.Name + ": --help asks for usage, not a call")
	case err != nil:
		return r.usage("facts: " + c.Name + ": " + err.Error())
	}
	ans := answerFacts(ctx, tool, callArgs)
	data, err := json.Marshal(ans)
	if err != nil {
		// Arguments or a rewrite that are not JSON are a claim nothing
		// can be read from, so it is answered as one that failed.
		ans = factsAnswer{Error: "the claim is not JSON: " + err.Error(), Replay: ans.Replay}
		if data, err = json.Marshal(ans); err != nil {
			fmt.Fprintf(r.Stderr, "%s: %v\n", r.Name, err)
			return ExitFailed
		}
	}
	fmt.Fprintf(r.Stdout, "%s\n", data)
	if ans.Error != "" {
		fmt.Fprintf(r.Stderr, "Error: %s\n", ans.Error)
		return ExitFailed
	}
	return ExitOK
}

// factsAnswer is the facts command's answer, an execution/facts answer
// as mcpserver serves one.
type factsAnswer struct {
	Facts  *factsClaim `json:"facts,omitempty"`
	Hint   bool        `json:"hint,omitempty"`
	Error  string      `json:"error,omitempty"`
	Replay string      `json:"replay"`
}

// factsClaim is an [agenttool.Facts]. Calls has no omitempty, so nil,
// the call itself, is written as null and an empty list as [], which a
// reader must not take for the call itself.
type factsClaim struct {
	Calls   []factCall      `json:"calls"`
	Rewrite json.RawMessage `json:"rewrite,omitempty"`
}

// factCall is an [agenttool.FactCall].
type factCall struct {
	Tool    string          `json:"tool"`
	Args    json.RawMessage `json:"args,omitempty"`
	Text    string          `json:"text,omitempty"`
	Implied bool            `json:"implied,omitempty"`
}

// answerFacts asks tool's claims about one call, and never runs it. A
// claim that panics is one nothing can be said about, an error, as a
// call that panics is.
func answerFacts(ctx context.Context, tool agenttool.Tool, args json.RawMessage) (a factsAnswer) {
	defer func() {
		if v := recover(); v != nil {
			a = factsAnswer{Error: fmt.Sprintf("facts of tool %q panicked: %v", tool.Name(), v), Replay: agenttool.ReplayUnknown.String()}
		}
	}()
	replay := agenttool.ReplayOf(ctx, tool, args)
	if replay == agenttool.ReplayKeyed {
		replay = agenttool.ReplayUnknown
	}
	a.Replay = replay.String()
	f, claims, err := agenttool.FactsOf(ctx, tool, args)
	switch {
	case !claims:
	case err != nil:
		a.Error = err.Error()
	default:
		a.Facts = &factsClaim{Rewrite: f.Rewrite}
		a.Hint = f.Hint
		if f.Calls != nil {
			a.Facts.Calls = make([]factCall, len(f.Calls))
			for i, fc := range f.Calls {
				a.Facts.Calls[i] = factCall{Tool: fc.Tool, Args: fc.Args, Text: fc.Text, Implied: fc.Implied}
			}
		}
	}
	return a
}

// own runs the program's own commands: help, with or without a command
// named, and schema.
func (r Runner) own(name string, args []string, cmds []Command) int {
	if name == "help" && len(args) == 0 {
		r.help(r.Stdout, cmds)
		return ExitOK
	}
	if len(args) != 1 {
		return r.usage(name + " takes one command")
	}
	c, ok := find(cmds, args[0])
	if !ok {
		return r.usage(fmt.Sprintf("unknown command %q", args[0]))
	}
	if name == "help" {
		var b strings.Builder
		writeCommand(&b, r.Name, c)
		io.WriteString(r.Stdout, b.String())
		return ExitOK
	}
	data, err := json.MarshalIndent(c.Schema, "", "  ")
	if err != nil {
		fmt.Fprintf(r.Stderr, "%s: schema of %s: %v\n", r.Name, c.Name, err)
		return ExitFailed
	}
	fmt.Fprintf(r.Stdout, "%s\n", data)
	return ExitOK
}

func (r Runner) help(w io.Writer, cmds []Command) {
	var b strings.Builder
	writeCalling(&b, r.Name)
	writeIndex(&b, cmds)
	io.WriteString(w, b.String())
}

func (r Runner) usage(msg string) int {
	fmt.Fprintf(r.Stderr, "%s: %s\nRun `%s help` for usage.\n", r.Name, msg, r.Name)
	return ExitUsage
}

func find(cmds []Command, name string) (Command, bool) {
	for _, c := range cmds {
		if c.Name == name {
			return c, true
		}
	}
	return Command{}, false
}

// parse reads a command's flags and JSON argument into the arguments
// object of a call. help reports a -h or --help the tool has no
// parameter of its own for.
func (r Runner) parse(c Command, args []string) (json.RawMessage, bool, error) {
	fs := flag.NewFlagSet(c.Name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var given []*value
	for _, f := range flagsOf(c.Params) {
		v := &value{param: f.param, path: f.path}
		fs.Var(v, v.name(), "")
		given = append(given, v)
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, true, nil
		}
		return nil, false, err
	}

	obj := map[string]json.RawMessage{}
	var text []byte // the JSON argument as given
	switch rest := fs.Args(); len(rest) {
	case 0:
	case 1:
		data := []byte(rest[0])
		if rest[0] == "-" {
			var err error
			if data, err = io.ReadAll(r.Stdin); err != nil {
				return nil, false, fmt.Errorf("reading the JSON argument from stdin: %w", err)
			}
		}
		text = bytes.TrimSpace(data)
		if err := checkObject(text); err != nil {
			return nil, false, err
		}
		if err := json.Unmarshal(text, &obj); err != nil {
			return nil, false, errors.New("the JSON argument is not a JSON object")
		}
	default:
		// A single quote inside a single-quoted object ends the quoting,
		// and the shell splits the object into words. Saying so is what
		// lets the caller fix the call rather than mangle the value.
		if strings.HasPrefix(rest[0], "{") && !json.Valid([]byte(rest[0])) {
			return nil, false, fmt.Errorf("the JSON argument reached the program as %d words: a single quote inside the single quotes ended them, and the shell split the rest. Give JSON that holds a single quote on stdin in a quoted heredoc instead: %s %s - <<'EOF'", len(rest), r.Name, c.Name)
		}
		return nil, false, fmt.Errorf("one JSON argument at most, after the flags; got %q", rest)
	}

	flagged := false
	for _, v := range given {
		entries, err := v.entries()
		if err != nil {
			return nil, false, err
		}
		for _, e := range entries {
			flagged = true
			if err := put(obj, e.path, e.data, v.name(), nil); err != nil {
				return nil, false, err
			}
		}
	}
	if !flagged && text != nil {
		// The arguments as the caller wrote them, which is what
		// Call.Args is, rather than re-encoded through a map.
		return json.RawMessage(text), false, nil
	}
	data, err := json.Marshal(obj)
	if err != nil {
		return nil, false, err
	}
	return data, false, nil
}

// checkObject refuses a JSON argument that is not an object, is not
// UTF-8, or names a property twice, which a decoder would settle
// silently by keeping the last.
func checkObject(text []byte) error {
	if !utf8.Valid(text) {
		return errors.New("the JSON argument is not valid UTF-8")
	}
	if len(text) == 0 || text[0] != '{' || !json.Valid(text) {
		return errors.New("the JSON argument is not a JSON object")
	}
	seen := map[string]bool{}
	dup := ""
	members(text, func(name string, _ json.RawMessage) {
		if seen[name] && dup == "" {
			dup = name
		}
		seen[name] = true
	})
	if dup != "" {
		return fmt.Errorf("the JSON argument gives %q twice", dup)
	}
	return nil
}

// put sets data at path in obj, the arguments object, descending
// through the objects on the way and making those it does not give. A
// value the JSON argument gives already is an error, as is a path
// through one that is not an object, so that a flag adds to the JSON
// and never replaces any of it. flag names the flag in the error, and
// done is the part of the path walked.
func put(obj map[string]json.RawMessage, path []string, data json.RawMessage, flag string, done []string) error {
	name := path[0]
	done = append(done, name)
	if len(path) == 1 {
		if _, ok := obj[name]; ok {
			return fmt.Errorf("--%s and the JSON argument both give %q", flag, strings.Join(done, "."))
		}
		obj[name] = data
		return nil
	}
	child := map[string]json.RawMessage{}
	if raw, ok := obj[name]; ok {
		if t := bytes.TrimSpace(raw); len(t) == 0 || t[0] != '{' || json.Unmarshal(t, &child) != nil {
			return fmt.Errorf("--%s: the JSON argument gives %q, which is not an object", flag, strings.Join(done, "."))
		}
	}
	if err := put(child, path[1:], data, flag, done); err != nil {
		return err
	}
	merged, err := json.Marshal(child)
	if err != nil {
		return err
	}
	obj[name] = merged
	return nil
}

// value is one flag: a parameter's or a field's. Each value given is
// converted by the parameter's type as it is parsed, so a wrong one is
// reported against its flag.
type value struct {
	param Param
	path  []string
	raw   []json.RawMessage
	keys  []string // a map's, one per raw
}

func (v *value) name() string { return strings.Join(v.path, ".") }

func (v *value) String() string { return "" }

func (v *value) Set(s string) error {
	if v.param.Map() {
		key, val, ok := strings.Cut(s, "=")
		if !ok || key == "" {
			return fmt.Errorf("%q is not key=value", s)
		}
		if slices.Contains(v.keys, key) {
			return fmt.Errorf("gives the key %q twice", key)
		}
		data, err := convert(v.param.Values, val)
		if err != nil {
			return err
		}
		v.keys = append(v.keys, key)
		v.raw = append(v.raw, data)
		return nil
	}
	if len(v.raw) > 0 && !v.param.Repeated() {
		return errors.New("given more than once")
	}
	data, err := convert(v.param.value(), s)
	if err != nil {
		return err
	}
	v.raw = append(v.raw, data)
	return nil
}

// IsBoolFlag lets a boolean flag stand alone, --verbose for
// --verbose=true, as the flag package allows; a repeated one too. A
// map of booleans takes key=value like any other map.
func (v *value) IsBoolFlag() bool {
	return v.param.value() == "boolean" && !v.param.Map()
}

// entry is one value a flag puts in the arguments, at its path.
type entry struct {
	path []string
	data json.RawMessage
}

// entries are what the flag puts in the arguments: nothing when it was
// not given, a value at its path, an array of what it was given when it
// repeats, or one value under each key of a map, so that the JSON
// argument may give the map's other keys.
func (v *value) entries() ([]entry, error) {
	switch {
	case len(v.raw) == 0:
		return nil, nil
	case v.param.Map():
		out := make([]entry, len(v.raw))
		for i, data := range v.raw {
			out[i] = entry{path: append(slices.Clone(v.path), v.keys[i]), data: data}
		}
		return out, nil
	case v.param.Repeated():
		data, err := json.Marshal(v.raw)
		if err != nil {
			return nil, err
		}
		return []entry{{path: v.path, data: data}}, nil
	}
	return []entry{{path: v.path, data: v.raw[0]}}, nil
}

// answerList is the --answer option: each one an [agenttool.Answer],
// given as an action alone, as the JSON object a form asks for, which
// accepts with it, or as {"action": …, "note": …, "content": …, "by": …},
// which says the action, what the user said with it and who gave it,
// [agenttool.ByHuman], [agenttool.ByPolicy] or [agenttool.ByAgent]. An
// object with an "action" member is the last; a form whose own field is
// named action is answered in that form, with the field in its content.
type answerList []agenttool.Answer

func (a *answerList) String() string { return "" }

func (a *answerList) Set(s string) error {
	switch act := agenttool.Action(s); act {
	case agenttool.ActionAccept, agenttool.ActionDecline, agenttool.ActionCancel:
		*a = append(*a, agenttool.Answer{Action: act})
		return nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &obj); err != nil || obj == nil {
		return errors.New(`an answer is accept, decline, cancel, a JSON object of a form's fields, or {"action": …, "note": …, "content": …, "by": …}`)
	}
	if _, ok := obj["action"]; !ok {
		*a = append(*a, agenttool.Answer{Action: agenttool.ActionAccept, Content: json.RawMessage(s)})
		return nil
	}
	var ans agenttool.Answer
	for k, v := range obj {
		var err error
		switch k {
		case "action":
			err = json.Unmarshal(v, &ans.Action)
		case "note":
			err = json.Unmarshal(v, &ans.Note)
		case "content":
			ans.Content = v
		case "by":
			// null is absent, as it is for the note and the content, and
			// as mcpserver reads it.
			err = json.Unmarshal(v, &ans.By)
		default:
			return fmt.Errorf(`an answer object with an action has the members action, note, content and by, not %q`, k)
		}
		if err != nil {
			return fmt.Errorf("an answer's %s is a string", k)
		}
	}
	// The action, and content only with accept, are checked now; the
	// content's members when the question they answer is asked.
	switch ans.Action {
	case agenttool.ActionAccept, agenttool.ActionDecline, agenttool.ActionCancel:
	default:
		return fmt.Errorf("an answer's action is accept, decline or cancel, not %q", ans.Action)
	}
	switch ans.By {
	case "", agenttool.ByHuman, agenttool.ByPolicy, agenttool.ByAgent:
	default:
		return fmt.Errorf("an answer's by is human, policy or agent, not %q", ans.By)
	}
	if ans.Action != agenttool.ActionAccept {
		// An empty object is no content, with any action.
		var content map[string]json.RawMessage
		if len(ans.Content) > 0 && string(ans.Content) != "null" && (json.Unmarshal(ans.Content, &content) != nil || len(content) > 0) {
			return fmt.Errorf("an answer has content only on accept, not on %s", ans.Action)
		}
		ans.Content = nil
	}
	*a = append(*a, ans)
	return nil
}

// call runs one call of tool through an [agenttool.Executor], so a panic
// is an error and a record is written as it would be in process, and
// reports its result.
func (r Runner) call(ctx context.Context, tool agenttool.Tool, args json.RawMessage, answers answerList, recordTo, outDir string) int {
	id := callID()
	exec := agenttool.Executor{}
	if recordTo != "" {
		f, err := os.OpenFile(recordTo, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			fmt.Fprintf(r.Stderr, "%s: --record: %v\n", r.Name, err)
			return ExitUsage
		}
		defer f.Close()
		rec := &recorder{f: f, tool: tool.Name()}
		exec.Recorder = rec.write
		defer func() {
			if err := rec.err(); err != nil {
				fmt.Fprintf(r.Stderr, "%s: --record: %v\n", r.Name, err)
			}
		}()
	}
	ask := &elicitor{answers: answers, ask: r.Ask}
	ctx = agenttool.ContextWithElicitor(ctx, ask.elicit)

	job := agenttool.Job{Tool: tool, Call: agenttool.Call{ID: id, Args: args, OnUpdate: r.progress}}
	var res agenttool.Result
	var err error
	for ev := range exec.Execute(ctx, []agenttool.Job{job}) {
		if ev.Final {
			res, err = ev.Result, ev.Err
		}
	}

	// The record of the result, as a recorder in process files the
	// Details of a completed call. A record that cannot be written is
	// reported and does not change the status: the call has happened.
	if exec.Recorder != nil {
		if rec, rerr := agenttool.RecordOf(res.Details); rerr != nil {
			fmt.Fprintf(r.Stderr, "%s: --record: %v\n", r.Name, rerr)
		} else if rec != nil {
			// A failed write is kept by the recorder and reported once,
			// on the way out.
			_ = exec.Recorder(agenttool.WithCall(ctx, job.Call), rec)
		}
	}

	if q, given, bad := ask.refused(); bad != nil {
		// The tool has run, and may have acted: what it did is reported
		// with the question, never dropped as if it had not run.
		out := question{Message: q.Message, Schema: q.Schema, URL: q.URL, AnswersGiven: given, Refused: bad.Error()}
		if err != nil {
			out.Error = err.Error()
		} else {
			out.Output = res.Output.String()
		}
		data, merr := json.Marshal(out)
		if merr != nil {
			fmt.Fprintf(r.Stderr, "%s: %v\n", r.Name, merr)
			return ExitFailed
		}
		fmt.Fprintf(r.Stdout, "%s\n", data)
		fmt.Fprintf(r.Stderr, "%s: %v; the command ran, and the tool was told the answer could not be given. Check what it did, then answer with the fields the question's schema defines, or with {\"action\": \"decline\", \"note\": \"...\"} to say no and why\n", r.Name, bad)
		return ExitAnswerRefused
	}
	if q, given, ok := ask.unanswered(); ok {
		out := question{Message: q.Message, Schema: q.Schema, URL: q.URL, AnswersGiven: given}
		if err != nil {
			out.Error = err.Error()
		} else {
			out.Output = res.Output.String()
		}
		data, merr := json.Marshal(out)
		if merr != nil {
			fmt.Fprintf(r.Stderr, "%s: %v\n", r.Name, merr)
			return ExitFailed
		}
		fmt.Fprintf(r.Stdout, "%s\n", data)
		fmt.Fprintf(r.Stderr, "%s: the tool asked a question nobody answered, and was told it was cancelled; to answer it, run the call again with --answer before the command\n", r.Name)
		return ExitNeedsAnswer
	}
	if unused := ask.unused(); unused > 0 {
		fmt.Fprintf(r.Stderr, "%s: %d --answer not used: the call asked fewer questions\n", r.Name, unused)
	}
	if err != nil {
		fmt.Fprintf(r.Stderr, "Error: %s\n", err)
		return ExitFailed
	}
	o := &output{w: r.Stdout, dir: outDir, program: r.Name}
	if err := o.write(res.Output); err != nil {
		// The call has happened, so the status says it succeeded: a
		// failure here read as the tool's would have a model correct
		// the call and run a side effect twice.
		fmt.Fprintf(r.Stderr, "%s: the call succeeded, but writing its output failed, so do not run it again for that: %v\n", r.Name, err)
	}
	return ExitOK
}

// progress writes a progress update to stderr, so that stdout holds the
// result alone.
func (r Runner) progress(res agenttool.Result) {
	if p, ok := res.Details.(agenttool.ProgressInfo); ok {
		switch {
		case p.Total > 0:
			fmt.Fprintf(r.Stderr, "[%g/%g] %s\n", p.Progress, p.Total, p.Message)
		default:
			fmt.Fprintf(r.Stderr, "[%g] %s\n", p.Progress, p.Message)
		}
		return
	}
	if s := res.Output.String(); s != "" {
		fmt.Fprintln(r.Stderr, strings.TrimRight(s, "\n"))
	}
}

// question is what stdout holds when a call stops for an answer.
type question struct {
	Message string `json:"message"`
	// Schema is the form the question asks for, and null for a
	// confirmation, which takes no fields: always present, so a model
	// can tell the two apart.
	Schema json.RawMessage `json:"schema"`
	URL    string          `json:"url,omitempty"`
	// AnswersGiven is how many --answer the call used before it
	// asked this; they are needed again, in order, when it runs again.
	AnswersGiven int `json:"answers_given"`
	// Refused is why an --answer given for it did not answer it.
	Refused string `json:"refused,omitempty"`
	// Output and Error are how the call ended once told the question
	// was cancelled, or its answer refused, so that nothing it returned
	// is lost.
	Output string `json:"output,omitempty"`
	Error  string `json:"error,omitempty"`
}

// elicitor answers a call's questions from --answer in the order the
// tool asks them, then from Ask, and otherwise answers
// [agenttool.ActionCancel] by [agenttool.ByPolicy], as a harness with
// nobody to ask does, and
// keeps the first question it answered so. Two questions a tool asks
// at once take the answers in whichever order they arrive, so such a
// tool is better answered by Ask.
type elicitor struct {
	mu      sync.Mutex
	answers answerList
	next    int
	ask     agenttool.Elicitor
	pending *agenttool.Elicitation
	given   int
	// bad is the first --answer that did not answer its question, badQ
	// that question and badGiven the answers used before it.
	bad      error
	badQ     agenttool.Elicitation
	badGiven int
}

func (e *elicitor) elicit(ctx context.Context, q agenttool.Elicitation) (agenttool.Answer, error) {
	e.mu.Lock()
	if e.next < len(e.answers) {
		a := e.answers[e.next]
		e.next++
		n := e.next
		// Content the question did not ask for is refused, not taken as
		// accept: the tool is told the answer could not be given, and the
		// run reports what it did with that.
		if err := q.Check(a); err != nil {
			err = fmt.Errorf("--answer %d does not answer %q: %w", n, q.Message, err)
			if e.bad == nil {
				e.bad, e.badQ, e.badGiven = err, q, n-1
			}
			e.mu.Unlock()
			return agenttool.Answer{}, err
		}
		e.mu.Unlock()
		if len(q.Schema) == 0 {
			// A confirmation's answer has no content; {} said nothing.
			a.Content = nil
		}
		return a, nil
	}
	ask := e.ask
	if ask == nil && e.pending == nil {
		e.pending = &q
		e.given = e.next
	}
	e.mu.Unlock()
	if ask == nil {
		// Nobody chose, and the program says it gave the answer by rule.
		return agenttool.Answer{Action: agenttool.ActionCancel, By: agenttool.ByPolicy}, nil
	}
	return ask(ctx, q)
}

// refused is the first --answer that did not answer its question, with
// the question and how many answers were used before it.
func (e *elicitor) refused() (agenttool.Elicitation, int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.badQ, e.badGiven, e.bad
}

// unused is how many --answer the call never asked for.
func (e *elicitor) unused() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.answers) - e.next
}

func (e *elicitor) unanswered() (agenttool.Elicitation, int, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pending == nil {
		return agenttool.Elicitation{}, 0, false
	}
	return *e.pending, e.given, true
}

// recorder appends each record of a call to a file as one line of JSON,
// synced before it returns, as [agenttool.RecordFunc] asks.
type recorder struct {
	mu    sync.Mutex
	f     *os.File
	tool  string
	first error
}

// recordLine is one line of a --record file.
type recordLine struct {
	Time time.Time       `json:"time"`
	Tool string          `json:"tool"`
	Call string          `json:"call,omitempty"`
	NS   string          `json:"ns"`
	Data json.RawMessage `json:"data"`
}

func (r *recorder) write(ctx context.Context, rec *agenttool.Record) error {
	line := recordLine{Time: time.Now().UTC(), Tool: r.tool, NS: rec.NS, Data: rec.Data}
	if call, ok := agenttool.CallFrom(ctx); ok {
		line.Call = call.ID
	}
	data, err := json.Marshal(line)
	if err != nil {
		return r.fail(err)
	}
	data = append(data, '\n')
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := r.f.Write(data); err != nil {
		return r.failLocked(err)
	}
	if err := r.f.Sync(); err != nil {
		return r.failLocked(err)
	}
	return nil
}

func (r *recorder) fail(err error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failLocked(err)
}

func (r *recorder) failLocked(err error) error {
	if r.first == nil {
		r.first = err
	}
	return err
}

// err is the first write that failed during the call. The tool saw it
// too and chose what to do; the program says so on stderr either way.
func (r *recorder) err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.first
}

// callID is a fresh call ID, unique enough that two runs' records do
// not collide in one --record file.
func callID() string {
	return "cli_" + rand.Text()
}

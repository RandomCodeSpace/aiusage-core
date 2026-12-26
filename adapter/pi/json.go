package pi

import "encoding/json"

// The decode layer is the privacy boundary, and it is an ALLOW-LIST rather than
// a filter applied afterwards. Every struct here names exactly the fields this
// adapter reads — ids, timestamps, model and provider names, tool names and
// counters — so encoding/json DISCARDS everything else while it parses. Prompt
// text, assistant text, thinking blocks, tool arguments, tool results, patch
// bodies and compaction summaries never become a value in this process: there
// is no field for them to land in.
//
// That is why `contentBlock` has no `arguments` and `entry` has no `summary`,
// even though both exist on disk and would have been convenient to keep.

// entry is one line of a pi/OpenClaw session transcript. The header
// (`type:"session"`) and the tree entries share this shape; unused variants
// (label, session_info, custom, custom_message) decode into it harmlessly and
// are ignored by apply.
type entry struct {
	Type      string   `json:"type"`
	ID        string   `json:"id"`
	Timestamp string   `json:"timestamp"`
	CWD       string   `json:"cwd"`      // session header only: the project path
	Provider  string   `json:"provider"` // model_change only
	ModelID   string   `json:"modelId"`  // model_change only
	Message   *message `json:"message"`  // message entries only
	// Usage on compaction / branch_summary entries: the cost of the LLM call
	// that generated the summary. `summary` itself is deliberately not decoded.
	// A Pi `usage` entry (0.86.0 and later) uses the same field, and it names its
	// own provider and model.
	Usage *usage `json:"usage"`
	Model string `json:"model"` // usage entries only
	Kind  string `json:"kind"`  // usage entries only: the source of the request
	// CustomType and Data are read for one OpenClaw entry only: the compaction
	// attempt. Data stays raw until the type is known, and attempt() then keeps
	// the counters and the model.
	CustomType string          `json:"customType"`
	Data       json.RawMessage `json:"data"`
	// SupersedesEntryID marks a message that an OpenClaw rewrite copied under a
	// new id. The original row stays in the transcript.
	SupersedesEntryID string `json:"supersedesEntryId"`
}

// compactionAttempt is the content of an OpenClaw compaction-attempt entry.
type compactionAttempt struct {
	Usage     *usage          `json:"usage"`
	Provider  string          `json:"provider"`
	Model     string          `json:"model"`
	Timestamp json.RawMessage `json:"timestamp"`
}

// attempt decodes the usage of one OpenClaw compaction request, or returns nil
// when this is another entry.
func (e entry) attempt() *compactionAttempt {
	if e.Type != "custom" || e.CustomType != compactionAttemptType {
		return nil
	}
	var a compactionAttempt
	if json.Unmarshal(e.Data, &a) != nil || a.Usage == nil || a.Usage.Input == nil || a.Usage.Output == nil {
		return nil
	}
	return &a
}

// message is one assistant/user/toolResult message. Only assistant messages
// carry usage; the rest are decoded to be recognised and dropped.
//
// Content is kept as raw bytes and decoded lazily by Blocks(), because the
// field is polymorphic: Pi writes a user message's content as an ARRAY of
// blocks and OpenClaw writes the same field as a plain STRING (both verified on
// live sessions). A struct that insisted on one shape would fail to decode the
// record and lose its usage object with it.
type message struct {
	Role          string          `json:"role"`
	Provider      string          `json:"provider"`
	Model         string          `json:"model"`
	API           string          `json:"api"`
	ResponseModel string          `json:"responseModel"`
	ResponseID    string          `json:"responseId"`
	StopReason    string          `json:"stopReason"`
	Usage         *usage          `json:"usage"`
	Content       json.RawMessage `json:"content"`
	// Timestamp is the time of the response in milliseconds. It stays the same
	// when OpenClaw copies the message to a new entry.
	Timestamp json.RawMessage `json:"timestamp"`
	// NestedCalls lists the calls that a Pi tool made, for example a codemode
	// script. The call arguments have no field here.
	NestedCalls *nestedCalls `json:"nestedCalls"`
	// CustomType and Details are read for one OpenClaw message only: the record
	// of a nested tool call. nested() keeps the tool name and the call id.
	CustomType string          `json:"customType"`
	Details    json.RawMessage `json:"details"`
}

type nestedCalls struct {
	Calls []nestedCall `json:"calls"`
}

type nestedCall struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// nested returns the tool calls that another tool made. The provider response
// does not contain them, so no usage object belongs to them.
func (m *message) nested() []nestedCall {
	if m.Role == "toolResult" && m.NestedCalls != nil {
		return m.NestedCalls.Calls
	}
	if m.Role != "custom" || m.CustomType != nestedToolType {
		return nil
	}
	var d struct {
		RunID string `json:"runId"`
		ID    string `json:"toolCallId"`
		Name  string `json:"toolName"`
	}
	if json.Unmarshal(m.Details, &d) != nil || d.ID == "" {
		return nil
	}
	return []nestedCall{{ID: d.RunID + "/" + d.ID, Name: d.Name}}
}

// millis reads a millisecond time, or returns zero for any other value.
func millis(raw json.RawMessage) int64 {
	var ms float64
	if json.Unmarshal(raw, &ms) != nil {
		return 0
	}
	return int64(ms)
}

// Blocks decodes the content array, or returns nothing when the field is a
// string, absent, or anything else. A decode failure is not an error: it means
// this message has no tool calls to report.
func (m *message) Blocks() []contentBlock {
	if m == nil || len(m.Content) == 0 || m.Content[0] != '[' {
		return nil
	}
	var blocks []contentBlock
	if err := json.Unmarshal(m.Content, &blocks); err != nil {
		return nil
	}
	return blocks
}

// contentBlock is one element of an assistant message's content array. Only the
// identity of a tool call survives the decode.
//
// There is NO `arguments` field, and that is the whole privacy story for
// activity: pi writes `arguments` as an arbitrary object (a shell command, a
// file path, a patch), and because nothing here names it, encoding/json throws
// it away as it parses rather than this package holding it and choosing not to
// use it. `text` and `thinking` are absent for the same reason.
type contentBlock struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

// usage is pi's usage object. input/output/cacheRead/cacheWrite are DISJOINT
// and totalTokens is their sum; reasoning is a SUBSET of output; cost is pi's
// own per-call computation in USD.
type usage struct {
	Input      *int64 `json:"input"`
	Output     *int64 `json:"output"`
	CacheRead  int64  `json:"cacheRead"`
	CacheWrite int64  `json:"cacheWrite"`
	// CacheWrite1h is the SUBSET of CacheWrite written with 1h retention. Only
	// Anthropic reports the split, and it is the one token count whose price
	// differs from its own siblings: pi-ai bills it at 2x the base INPUT rate
	// while a 5m write goes at the cacheWrite rate. Dropping it would leave the
	// pricing engine to charge every write at the 5m rate — an under-price that
	// is silent because the token totals still add up.
	CacheWrite1h int64  `json:"cacheWrite1h"`
	Reasoning    *int64 `json:"reasoning"`
	// OpenClaw native transports use this spelling. Presence distinguishes
	// an explicit zero from older Pi-shaped rows using reasoning.
	ReasoningTokens *int64 `json:"reasoningTokens"`
	TotalTokens     int64  `json:"totalTokens"`
	Cost            cost   `json:"cost"`
	// UsageReport is OpenClaw's own statement about these counters. With the
	// state "unavailable" the provider gave no complete report, and the numbers
	// can be estimates of OpenClaw.
	UsageReport struct {
		State string `json:"state"`
	} `json:"usageReport"`
}

// unavailable reports that OpenClaw itself does not count this usage.
func (u usage) unavailable() bool { return u.UsageReport.State == "unavailable" }

// cost is the USD breakdown pi stamps beside the token counts.
type cost struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
	Total      float64 `json:"total"`
	// Status is "partial" when OpenClaw had no rate for some of the tokens.
	Status string `json:"status"`
}

// auditPayload is the ALLOW-LIST persisted in UsageEvent.Raw. It is built by
// naming fields, never by stripping content out of the original line, so a new
// field the harness starts writing cannot leak into the ledger by default. It is
// an audit record, not a backfill source: everything cost and reporting need is
// already in the event's own columns.
type auditPayload struct {
	Entry         string  `json:"entry"`
	Type          string  `json:"type"`
	Timestamp     string  `json:"timestamp,omitempty"`
	Session       string  `json:"session,omitempty"`
	Provider      string  `json:"provider,omitempty"`
	Model         string  `json:"model,omitempty"`
	API           string  `json:"api,omitempty"`
	ResponseModel string  `json:"responseModel,omitempty"`
	ResponseID    string  `json:"responseId,omitempty"`
	StopReason    string  `json:"stopReason,omitempty"`
	Input         int64   `json:"input"`
	Output        int64   `json:"output"`
	CacheRead     int64   `json:"cacheRead"`
	CacheWrite    int64   `json:"cacheWrite"`
	CacheWrite1h  int64   `json:"cacheWrite1h,omitempty"`
	Reasoning     int64   `json:"reasoning"`
	TotalTokens   int64   `json:"totalTokens"`
	CostUSD       float64 `json:"costUSD"`
}

// auditJSON renders the allow-listed payload. Best-effort: an un-marshalable
// payload yields an empty raw rather than dropping the event.
func auditJSON(p auditPayload) string {
	b, err := json.Marshal(p)
	if err != nil {
		return ""
	}
	return string(b)
}

package server

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/jakewan/field-docket/internal/store"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fixedStart is the instant the test clock begins at. It is deliberately not
// UTC-midnight and not the local zone, so a spec that accidentally depends on
// either shows up as a failure rather than passing by coincidence.
var fixedStart = time.Date(2026, 3, 14, 9, 26, 53, 0, time.UTC)

// advancingClock returns a clock that moves forward by step on every call.
//
// Tests must not rely on the wall clock for ordering. Two observations recorded
// in the same millisecond tie on recorded_at, and the id tiebreak is random
// within that millisecond (UUIDv7 leaves the sub-millisecond bits random), so
// "most recent first" would be genuinely undefined rather than merely flaky.
func advancingClock(step time.Duration) func() time.Time {
	current := fixedStart
	return func() time.Time {
		t := current
		current = current.Add(step)
		return t
	}
}

// newTestStore opens a store isolated under t.TempDir() with a deterministic
// clock, so specs never touch the real XDG state directory.
func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(
		context.Background(),
		filepath.Join(t.TempDir(), "field-docket.db"),
		store.WithClock(advancingClock(time.Second)),
	)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("store close: %v", cerr)
		}
	})
	return st
}

// connect stands up the server over an in-memory transport and returns a
// connected client session, registering cleanup for both ends. Every behavior
// spec needs a live client/server pair and the wiring is identical across them.
func connect(t *testing.T, srv *mcp.Server) *mcp.ClientSession {
	t.Helper()
	return connectAs(t, srv, "test-client")
}

// connectAs is connect under a chosen client name. Attribution is derived from
// the connecting client rather than passed as input, so a spec needing two
// agents in one store connects two clients to one server.
func connectAs(t *testing.T, srv *mcp.Server, clientName string) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	serverSession, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() {
		if cerr := serverSession.Close(); cerr != nil {
			t.Errorf("server session close: %v", cerr)
		}
	})

	client := mcp.NewClient(&mcp.Implementation{Name: clientName, Version: "0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() {
		if cerr := clientSession.Close(); cerr != nil {
			t.Errorf("client session close: %v", cerr)
		}
	})
	return clientSession
}

// recordOverHandshake records one observation as a client on a protocol older
// than 2026-07-28 does: an initialize handshake carrying the client's name, then
// a tools/call with no per-request metadata. It fails the test unless the
// record is accepted.
//
// The SDK client cannot stand in here. It always tries server/discover first,
// and against a server that declines 2026-07-28 its fallback to initialize is
// refused as a duplicate, because the server records the session's identity
// while answering discover (go-sdk v1.7.0, mcp/server.go discover). A real
// older client never sends discover, so the messages are written by hand.
func recordOverHandshake(t *testing.T, srv *mcp.Server, clientName string, args map[string]any) {
	t.Helper()
	c := newRawClient(t, srv)
	c.send("init", "initialize", map[string]any{
		"protocolVersion": "2025-11-25",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": clientName, "version": "0"},
	})
	c.receive("initialize")
	c.send(nil, "notifications/initialized", map[string]any{})
	c.record("call", args, nil)
}

// rawClient drives a server session with hand-written JSON-RPC over the
// in-memory transport, for request sequences the SDK client never sends.
type rawClient struct {
	t    *testing.T
	ctx  context.Context
	conn mcp.Connection
}

func newRawClient(t *testing.T, srv *mcp.Server) *rawClient {
	t.Helper()
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	serverSession, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() {
		if cerr := serverSession.Close(); cerr != nil {
			t.Errorf("server session close: %v", cerr)
		}
	})
	conn, err := clientTransport.Connect(ctx)
	if err != nil {
		t.Fatalf("client transport connect: %v", err)
	}
	t.Cleanup(func() {
		if cerr := conn.Close(); cerr != nil {
			t.Errorf("client connection close: %v", cerr)
		}
	})
	return &rawClient{t: t, ctx: ctx, conn: conn}
}

// send writes one request, or a notification where id is nil.
func (c *rawClient) send(id any, method string, params any) {
	c.t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		c.t.Fatalf("marshal %s params: %v", method, err)
	}
	msg := &jsonrpc.Request{Method: method, Params: raw}
	if id != nil {
		if msg.ID, err = jsonrpc.MakeID(id); err != nil {
			c.t.Fatalf("make id: %v", err)
		}
	}
	if werr := c.conn.Write(c.ctx, msg); werr != nil {
		c.t.Fatalf("write %s: %v", method, werr)
	}
}

// receive reads the next message, which must be a successful response.
func (c *rawClient) receive(method string) json.RawMessage {
	c.t.Helper()
	msg, err := c.conn.Read(c.ctx)
	if err != nil {
		c.t.Fatalf("read %s response: %v", method, err)
	}
	resp, ok := msg.(*jsonrpc.Response)
	if !ok {
		c.t.Fatalf("%s: got %T, want a response", method, msg)
	}
	if resp.Error != nil {
		c.t.Fatalf("%s failed: %v", method, resp.Error)
	}
	return resp.Result
}

// record calls record_observation with the given _meta, nil for none, and
// fails the test if the tool refuses it.
func (c *rawClient) record(id string, args, meta map[string]any) {
	c.t.Helper()
	params := map[string]any{"name": "record_observation", "arguments": args}
	if meta != nil {
		params["_meta"] = meta
	}
	c.send(id, "tools/call", params)
	var res struct {
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(c.receive("tools/call"), &res); err != nil {
		c.t.Fatalf("decode tools/call result: %v", err)
	}
	if res.IsError {
		c.t.Fatalf("record %q was refused", id)
	}
}

// newTestSession is the common setup: a temp-dir store behind a connected
// client session.
func newTestSession(t *testing.T) *mcp.ClientSession {
	t.Helper()
	return connect(t, New(newTestStore(t), nil))
}

// callTool invokes a tool and fails the test if the call itself errored.
// A tool-level error (res.IsError) is returned to the caller to assert on.
func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      name,
		Arguments: args,
	})
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	return res
}

// errorText pulls the human-readable message out of a tool-error result.
func errorText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) == 0 {
		return ""
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected text content in tool error, got %T", res.Content[0])
	}
	return tc.Text
}

// decodeStructured round-trips a result's structured output into out. The SDK
// hands back a decoded value rather than raw JSON, so re-marshalling is how a
// spec asserts against the wire shape the client actually sees.
func decodeStructured(t *testing.T, res *mcp.CallToolResult, out any) {
	t.Helper()
	if res.IsError {
		t.Fatalf("tool returned error: %s", errorText(t, res))
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("decode structured content: %v", err)
	}
}

// reviewResult mirrors review_observations' output for assertions.
type reviewResult struct {
	Observations []struct {
		ID          string `json:"id"`
		RecordedAt  string `json:"recorded_at"`
		Class       string `json:"class"`
		Observation string `json:"observation"`
		ScopeKind   string `json:"scope_kind"`
		ScopeRef    string `json:"scope_ref"`
		Subject     string `json:"subject"`
		Agent       string `json:"agent"`
		Model       string `json:"model"`

		// Decoded from the wire rather than mirrored from observationView, so a
		// truncation flag dropped from the emitted JSON surfaces as a failing
		// assertion rather than as a struct that still compiles.
		ObservationTruncated bool `json:"observation_truncated"`
	} `json:"observations"`
	ClassCounts []struct {
		Class string `json:"class"`
		Count int    `json:"count"`
	} `json:"class_counts"`
	AgentCounts []struct {
		Agent string `json:"agent"`
		Count int    `json:"count"`
	} `json:"agent_counts"`
	// Model is a pointer because the bucket for observations written before the
	// field existed is labelled null, distinct from "" for a caller that
	// omitted it.
	ModelCounts []struct {
		Model *string `json:"model"`
		Count int     `json:"count"`
	} `json:"model_counts"`
	Total     int  `json:"total"`
	Truncated bool `json:"truncated"`
}

func review(t *testing.T, cs *mcp.ClientSession, args map[string]any) reviewResult {
	t.Helper()
	var out reviewResult
	decodeStructured(t, callTool(t, cs, "review_observations", args), &out)
	return out
}

// TestAcceptanceRecordThenReview drives the whole chain end to end: MCP stdio
// contract, tool handler, SQLite store, and read-back. It is the spec the
// implementation is grown against, and stays red until every layer exists.
func TestAcceptanceRecordThenReview(t *testing.T) {
	cs := newTestSession(t)

	first := callTool(t, cs, "record_observation", map[string]any{
		"observation": "The retry budget is consumed before the first backoff.",
		"class":       "correctness",
		"scope_ref":   "jakewan/field-docket",
	})
	if first.IsError {
		t.Fatalf("first record failed: %s", errorText(t, first))
	}

	second := callTool(t, cs, "record_observation", map[string]any{
		"observation": "Config errors name the field but not the file.",
		"class":       "diagnostics",
		"scope_ref":   "jakewan/field-docket",
	})
	if second.IsError {
		t.Fatalf("second record failed: %s", errorText(t, second))
	}

	var recorded struct {
		ID         string `json:"id"`
		RecordedAt string `json:"recorded_at"`
	}
	decodeStructured(t, first, &recorded)
	if recorded.ID == "" {
		t.Error("record_observation returned an empty id")
	}
	if recorded.RecordedAt == "" {
		t.Error("record_observation returned an empty recorded_at")
	}

	got := review(t, cs, nil)

	if got.Total != 2 {
		t.Errorf("total = %d, want 2", got.Total)
	}
	if got.Truncated {
		t.Error("truncated = true, want false: two observations fit under the default limit")
	}
	if len(got.Observations) != 2 {
		t.Fatalf("returned %d observations, want 2", len(got.Observations))
	}

	// Most recent first: the second observation was recorded a tick later.
	if got.Observations[0].Class != "diagnostics" {
		t.Errorf("first result class = %q, want %q (most recent first)",
			got.Observations[0].Class, "diagnostics")
	}
	if got.Observations[1].Class != "correctness" {
		t.Errorf("second result class = %q, want %q", got.Observations[1].Class, "correctness")
	}

	// Both observations carry the scope they were recorded with, and the
	// default scope_kind applied without being passed.
	for i, obs := range got.Observations {
		if obs.ScopeKind != "project" {
			t.Errorf("observation %d scope_kind = %q, want %q (the default)", i, obs.ScopeKind, "project")
		}
		if obs.ScopeRef != "jakewan/field-docket" {
			t.Errorf("observation %d scope_ref = %q, want %q", i, obs.ScopeRef, "jakewan/field-docket")
		}
	}

	if len(got.ClassCounts) != 2 {
		t.Fatalf("class_counts has %d entries, want 2", len(got.ClassCounts))
	}
	for _, cc := range got.ClassCounts {
		if cc.Count != 1 {
			t.Errorf("class %q count = %d, want 1", cc.Class, cc.Count)
		}
	}
}

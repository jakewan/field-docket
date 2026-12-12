// Package server builds the field-docket MCP server: it owns the tool contract
// and the store-backed handlers behind it.
//
// The split of responsibility is deliberate — this server is pure mechanism. It
// records observations and reads them back. It does not interpret a class, a
// scope, or a subject; those are caller-defined strings, stored and returned
// without interpretation. (Surrounding whitespace and — for the caller-written
// grouping keys, class and scope_ref — case are normalised on write, which is
// not interpretation: no value is ever rejected for its content. model is a
// caller-written grouping key too, and normalised the same way. agent is also
// grouped, but it is the client's own name rather than something the caller
// writes, so it is stored as supplied and matched exactly.) Deciding what a
// body of observations means is the calling agent's job, and will become a
// separate tool operating on a separate entity.
//
// The invariant that shapes this package: recording is separated from
// adjudication. record_observation refuses malformed input and nothing else. No
// stored state can cause a write to be declined — see
// TestRecordRefusesOnlyMalformedInput, which asserts the refusal set exactly so
// that adding a state-derived refusal fails the build rather than passing
// quietly.
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/jakewan/field-docket/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// serverName is the programmatic MCP identifier — lowercase, matching the
// binary, the Go module, and the mcpServers config key. serverTitle is the
// human-readable display name a client shows when it has one.
const (
	serverName  = "field-docket"
	serverTitle = "Field Docket"
)

// serverVersion is the release identity reported to MCP clients in the
// initialize handshake. It is overridden at build time via
// -ldflags "-X .../internal/server.serverVersion=<version>" (see the justfile,
// which derives the value from git describe); the "dev" default marks a build
// produced without that injection (plain go build, go test, go install).
//
// No unit test can guard the injection: asserting that the handshake reports
// this variable's value holds whatever the -X path says, and the linker ignores
// an -X naming a symbol that does not exist. The guard is the release-config
// snapshot build in CI, which resolves the symbol for real.
var serverVersion = "dev"

// scopeKinds is the recommended vocabulary published in the tool schema.
//
// It is a hint, not a storage constraint: the column accepts any string. The
// schema rejects an unrecognised value at the MCP boundary so a typo is caught
// loudly, while leaving the stored vocabulary open — constraining it in SQL
// would hard-code one caller's taxonomy into a general-purpose store.
var scopeKinds = []any{scopeProject, scopeUser}

const (
	scopeProject = "project"
	scopeUser    = "user"
)

// deps carries what the handlers need.
type deps struct {
	store *store.Store

	// unavailable, when non-nil, is why this server has no usable store, and
	// store is nil. Both tools return it instead of serving.
	unavailable error
}

// New builds the field-docket MCP server with both tools registered.
//
// unavailable states why the store cannot be served, or is nil in the ordinary
// case; st is nil exactly when it is set. The server is still constructed and
// still speaks MCP, because the reason has to reach a person and the only
// channel that does is a tool result: a process that exits at startup puts its
// explanation on stderr, which an MCP client captures to a log file, leaving the
// calling agent to observe nothing but a missing tool.
func New(st *store.Store, unavailable error) *mcp.Server {
	d := &deps{store: st, unavailable: unavailable}

	s := mcp.NewServer(&mcp.Implementation{
		Name:    serverName,
		Title:   serverTitle,
		Version: serverVersion,
	}, nil)
	s.AddReceivingMiddleware(tolerateNullArguments)

	mcp.AddTool(s, &mcp.Tool{
		Name:        "record_observation",
		Description: recordDescription,
		InputSchema: recordSchema(),
	}, d.recordObservation)

	// MCP's readOnlyHint defaults to false (go-sdk mcp.ToolAnnotations), so a
	// client that gates writes — Claude Code's plan mode, for one — treats an
	// unannotated tool as a write and prompts before every read. Were that
	// default to flip, the annotation would be redundant rather than wrong.
	// record_observation stays unannotated: it is a write.
	mcp.AddTool(s, &mcp.Tool{
		Name:        "review_observations",
		Description: reviewDescription,
		InputSchema: reviewSchema(),
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: new(false),
		},
	}, d.reviewObservations)

	return s
}

// tolerateNullArguments rewrites a tools/call whose arguments are the literal
// JSON null to having no arguments at all, so a default-carrying input schema
// behaves the same as an omitted arguments field.
//
// Without it the SDK unmarshals a null payload into a nil arguments map and then
// panics applying a schema default into it, tearing down the session over
// non-conforming-but-harmless input. The SDK allocates the map and then
// overwrites it: it guards on len(data) > 0, and the literal "null" is four
// bytes, so it passes that guard and unmarshalling nils the map (go-sdk
// mcp/tool.go, applySchema). jsonschema-go then writes into it via reflect
// SetMapIndex (jsonschema-go jsonschema/validate.go, applyDefaults).
//
// Note the absent and literal-null cases differ: with arguments omitted the map
// stays non-nil and defaults apply cleanly, which is why a test that only omits
// a defaulted field exercises the safe path and would not catch a regression
// here. If a future SDK fixed the nil-map path, this middleware would become a
// no-op rather than a hazard.
//
// It fires whenever a non-required property carries a default, which is true of
// both tools here — review's limit and record's scope_kind — so the middleware
// is registered server-wide rather than reasoned about per tool.
func tolerateNullArguments(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if call, ok := req.(*mcp.CallToolRequest); ok && call.Params != nil {
			if bytes.Equal(bytes.TrimSpace(call.Params.Arguments), []byte("null")) {
				call.Params.Arguments = nil
			}
		}
		return next(ctx, method, req)
	}
}

// clientName reports the recording client's name as the peer supplied it with
// this request, or, for a request that carries none on a protocol whose requests
// do not describe themselves, as it supplied it in the session's initialize
// handshake; "" when neither supplied one.
//
// Derived rather than accepted as input: the caller cannot get it wrong or omit
// it, and it is one fewer field in the tool contract.
//
// Read per request because that is the finest grain the protocol carries it at.
// Through 2025-11-25 the name arrives once, in the initialize handshake; from
// 2026-07-28 each request describes itself in its _meta, where clientInfo is
// optional and a client can change it mid-session.
//
// It does not use ServerRequest.ClientInfo (go-sdk mcp/shared.go), whose
// fallback reads whatever session state the SDK holds: under 2026-07-28 that
// state is synthesised from the latest server/discover or the first request
// (go-sdk mcp/server.go, discover and handle), so the fallback would store
// another request's name on an observation whose own request carried none —
// including a later request with no _meta at all, which the SDK reads as an
// older-protocol request and admits because that synthesised state exists.
//
// A nil request or one with no params or no session reads as carrying no name,
// rather than a panic tearing down the session — the failure class
// tolerateNullArguments exists to prevent.
func clientName(req *mcp.CallToolRequest) string {
	if req == nil {
		return ""
	}
	var meta map[string]any
	if req.Params != nil {
		meta = req.Params.GetMeta()
	}
	if v, named := meta[mcp.MetaKeyClientInfo]; named {
		return metaClientName(v)
	}
	if v, ok := meta[mcp.MetaKeyProtocolVersion].(string); ok && v >= selfDescribingProtocol {
		return ""
	}
	return handshakeClientName(req.Session)
}

// selfDescribingProtocol is the first protocol version whose requests carry the
// client's identity in their own _meta. It mirrors the go-sdk's unexported
// protocolVersion20260728, which validateRequestMeta (go-sdk mcp/shared.go)
// compares the same way: protocol versions are ISO dates, so string order is
// release order. If the SDK moved that boundary, a request it treats as
// self-describing could still reach the handshake fallback here, or the
// reverse.
const selfDescribingProtocol = "2026-07-28"

// metaClientName decodes the name from a request's clientInfo value. The SDK has
// already refused an undecodable one on a request declaring selfDescribingProtocol
// or later; on any other request an undecodable value is a name that did not
// arrive, so it reads as "" rather than reaching for the session's.
func metaClientName(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	var info mcp.Implementation
	if json.Unmarshal(raw, &info) != nil {
		return ""
	}
	return info.Name
}

// handshakeClientName reports the client name from the session's initialize
// handshake, and "" for session state the SDK synthesised from a newer-protocol
// request. The protocol version recorded with that state tells them apart:
// server/discover and a first request are admitted only at selfDescribingProtocol
// or later (go-sdk mcp/server.go, handle), while initialize records the version
// the client asked for. A client that asked initialize for selfDescribingProtocol
// or later is negotiated down to an older version yet reads here as having no
// handshake name, which loses a name rather than misattributing one.
func handshakeClientName(ss *mcp.ServerSession) string {
	if ss == nil {
		return ""
	}
	p := ss.InitializeParams()
	if p == nil || p.ClientInfo == nil || p.ProtocolVersion >= selfDescribingProtocol {
		return ""
	}
	return p.ClientInfo.Name
}

// mustSchema builds an input schema for T, panicking on failure.
//
// A schema-build failure is a programmer error in the struct definition, not
// runtime input, so it panics at construction rather than degrading a tool to
// missing defaults or bounds at call time.
func mustSchema[T any](tool string) *jsonschema.Schema {
	s, err := jsonschema.For[T](nil)
	if err != nil {
		panic(fmt.Sprintf("server: building %s input schema: %v", tool, err))
	}
	return s
}

// jsonString renders s as a JSON string literal for use as a schema default.
func jsonString(s string) json.RawMessage {
	raw, err := json.Marshal(s)
	if err != nil {
		panic(fmt.Sprintf("server: encoding schema default %q: %v", s, err))
	}
	return raw
}

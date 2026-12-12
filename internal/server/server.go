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
// this request, or, on a protocol whose requests do not carry it, as it supplied
// it in the session's initialize handshake; "" when the peer supplied none.
//
// Derived rather than accepted as input: the caller cannot get it wrong or omit
// it, and it is one fewer field in the tool contract.
//
// Read per request because that is the finest grain the protocol carries it at.
// Through 2025-11-25 the name arrives once, in the initialize handshake; from
// 2026-07-28 each request describes itself in its _meta, where clientInfo is
// optional and a client can change it mid-session. ClientInfo prefers a name in
// the request's _meta on any protocol and otherwise falls back to the session's
// (go-sdk mcp/shared.go, ServerRequest.ClientInfo) — a fallback its own doc
// comment describes as meant for older-protocol requests. Under 2026-07-28 the
// session's identity is synthesised from the latest server/discover, or from the
// first request where no discover came first (go-sdk mcp/server.go, discover and
// handle), so falling back there would store another request's name on an
// observation whose own request carried none. A request on that protocol is
// therefore taken at its word, and one carrying no name records "".
//
// ClientInfo tolerates a request with no params or no session, but not a nil
// request, whose params it reads first; the guard keeps that a "" rather than a
// panic tearing down the session — the failure class tolerateNullArguments
// exists to prevent.
func clientName(req *mcp.CallToolRequest) string {
	if req == nil {
		return ""
	}
	if describesItself(req) {
		if _, named := req.Params.GetMeta()[mcp.MetaKeyClientInfo]; !named {
			return ""
		}
	}
	info := req.ClientInfo()
	if info == nil {
		return ""
	}
	return info.Name
}

// selfDescribingProtocol is the first protocol version whose requests carry the
// client's identity in their own _meta. It mirrors the go-sdk's unexported
// protocolVersion20260728, which validateRequestMeta (go-sdk mcp/shared.go)
// compares the same way: protocol versions are ISO dates, so string order is
// release order. If the SDK moved that boundary, a request it treats as
// self-describing could still reach the session fallback here, or the reverse.
const selfDescribingProtocol = "2026-07-28"

// describesItself reports whether req follows a protocol whose requests carry
// the client's identity themselves, judged from the request's own _meta as the
// SDK judges it.
func describesItself(req *mcp.CallToolRequest) bool {
	if req.Params == nil {
		return false
	}
	v, ok := req.Params.GetMeta()[mcp.MetaKeyProtocolVersion].(string)
	return ok && v >= selfDescribingProtocol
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

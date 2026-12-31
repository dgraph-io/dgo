/*
 * SPDX-FileCopyrightText: © 2017-2025 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package dgo

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/protoadapt"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/dgraph-io/dgo/v250/protos/api"
)

func TestParseAbortReason(t *testing.T) {
	cases := map[string]AbortReason{
		"conflict: Transaction has been aborted. Please retry": AbortReasonConflict,
		"predicate-move: Transaction has been aborted. Please retry. Commits on predicate name are " +
			"blocked due to predicate move": AbortReasonPredicateMove,
		// The detail can contain colons of its own; only the first one delimits the category.
		"predicate-move: Transaction has been aborted. Please retry. Mutation done in group: 1. " +
			"Predicate name assigned to 2": AbortReasonPredicateMove,
		"stale-startts: Transaction has been aborted. Please retry. Its start timestamp is older " +
			"than ...": AbortReasonStaleStartTs,
		"  CONFLICT : detail": AbortReasonConflict,
		"conflict":            AbortReasonConflict,

		// A server without abort reasons, or a cause the server leaves uncategorized.
		"Transaction has been aborted. Please retry":                            AbortReasonUnknown,
		"Transaction has been aborted. Please retry. Tablet for name is nil":    AbortReasonUnknown,
		"Transaction has been aborted. Please retry. context deadline exceeded": AbortReasonUnknown,
		"": AbortReasonUnknown,
		// A category this client does not know about yet.
		"predicate-unavailable: something": AbortReasonUnknown,
	}
	for msg, want := range cases {
		require.Equal(t, want, ParseAbortReason(msg), "ParseAbortReason(%q)", msg)
	}
}

// fakeAlpha is an api.DgraphClient standing in for an Alpha, so the abort paths can be tested
// without a cluster. A method it does not define panics through the nil embedded interface.
type fakeAlpha struct {
	api.DgraphClient

	mutateErr error // returned by Query for a request that carries mutations
	queryErr  error // returned by Query for a request that carries none
	commitErr error // returned by CommitOrAbort for a commit; a discard always succeeds
}

func (f *fakeAlpha) Query(_ context.Context, req *api.Request, _ ...grpc.CallOption) (
	*api.Response, error) {

	err := f.queryErr
	if len(req.Mutations) > 0 {
		err = f.mutateErr
	}
	if err != nil {
		return nil, err
	}
	return &api.Response{Txn: &api.TxnContext{StartTs: 1}}, nil
}

func (f *fakeAlpha) CommitOrAbort(_ context.Context, tc *api.TxnContext, _ ...grpc.CallOption) (
	*api.TxnContext, error) {

	if tc.Aborted || f.commitErr == nil {
		return tc, nil
	}
	return nil, f.commitErr
}

// requireErrAborted fails unless err is ErrAborted itself. That is what a caller's
// err == dgo.ErrAborted needs; require.ErrorIs would also accept a wrapping error.
func requireErrAborted(t *testing.T, err error) {
	t.Helper()
	require.True(t, err == ErrAborted, "want ErrAborted itself, got %T: %v", err, err)
}

// requireNoAbort checks the accessors of a transaction the server did not abort.
func requireNoAbort(t *testing.T, txn *Txn) {
	t.Helper()
	require.Equal(t, AbortReasonUnknown, txn.AbortReason())
	require.Empty(t, txn.AbortMessage())
}

var setName = &api.Mutation{SetNquads: []byte(`_:a <name> "a" .`)}

// TestTxnAbort covers every place the server can abort a transaction, for every kind of abort
// message: the caller gets ErrAborted itself, and the transaction reports the reason.
func TestTxnAbort(t *testing.T) {
	const legacy = "Transaction has been aborted. Please retry"
	require.Equal(t, legacy, ErrAborted.Error())

	// category is the error detail a server with structured abort reasons attaches.
	category := func(reason string) protoadapt.MessageV1 {
		return &errdetails.ErrorInfo{Reason: reason, Domain: abortErrorInfoDomain}
	}

	messages := []struct {
		name    string
		msg     string                 // the Aborted status message from the server
		details []protoadapt.MessageV1 // the details on that status, if the server sent any
		reason  AbortReason
		wantMsg string // what AbortMessage returns, if not msg
	}{
		{name: "conflict", reason: AbortReasonConflict,
			msg: "conflict: " + legacy + ". Another transaction committed to one of the same keys"},
		{name: "predicate move", reason: AbortReasonPredicateMove,
			msg: "predicate-move: " + legacy + ". Commits on predicate name are blocked due to " +
				"predicate move"},
		{name: "stale start ts", reason: AbortReasonStaleStartTs,
			msg: "stale-startts: " + legacy + ". Its start timestamp is older than ..."},
		{name: "server without abort reasons", reason: AbortReasonUnknown, msg: legacy},
		{name: "uncategorized cause", reason: AbortReasonUnknown,
			msg: legacy + ". Tablet for name is nil"},
		{name: "category this client does not know", reason: AbortReasonUnknown,
			msg: "predicate-unavailable: " + legacy},
		{name: "no message", reason: AbortReasonUnknown, msg: "", wantMsg: legacy},

		// A server that also sends the category as an error detail. The detail decides.
		{name: "detail, conflict", reason: AbortReasonConflict,
			msg:     "conflict: " + legacy + ". Another transaction committed to one of the same keys",
			details: []protoadapt.MessageV1{category("conflict")}},
		{name: "detail, predicate move", reason: AbortReasonPredicateMove,
			msg:     "predicate-move: " + legacy + ". Commits on predicate name are blocked",
			details: []protoadapt.MessageV1{category("predicate-move")}},
		{name: "detail, stale start ts", reason: AbortReasonStaleStartTs,
			msg:     "stale-startts: " + legacy + ". Its start timestamp is older than ...",
			details: []protoadapt.MessageV1{category("stale-startts")}},
		{name: "detail, message without a prefix", reason: AbortReasonStaleStartTs,
			msg:     legacy + ". Reworded by a later server",
			details: []protoadapt.MessageV1{category("stale-startts")}},
		{name: "detail, message with another prefix", reason: AbortReasonConflict,
			msg:     "predicate-move: " + legacy,
			details: []protoadapt.MessageV1{category("conflict")}},
		// Neither the detail nor the prefix names a category this client knows.
		{name: "detail with a category this client does not know", reason: AbortReasonUnknown,
			msg:     "predicate-unavailable: " + legacy,
			details: []protoadapt.MessageV1{category("predicate-unavailable")}},
		// A detail whose reason this client does not recognize: the prefix on the message decides.
		{name: "detail in a spelling this client does not know, known prefix",
			reason:  AbortReasonConflict,
			msg:     "conflict: " + legacy + ". Another transaction committed to one of the same keys",
			details: []protoadapt.MessageV1{category("CONFLICT")}},
		{name: "unrecognized reason before a recognized one", reason: AbortReasonStaleStartTs,
			msg:     "conflict: " + legacy,
			details: []protoadapt.MessageV1{category("LATER_SPELLING"), category("stale-startts")}},
		{name: "detail from another domain is ignored", reason: AbortReasonPredicateMove,
			msg: "predicate-move: " + legacy,
			details: []protoadapt.MessageV1{
				&errdetails.ErrorInfo{Reason: "conflict", Domain: "example.com"}}},
		{name: "detail after details of other kinds", reason: AbortReasonConflict,
			msg: legacy,
			details: []protoadapt.MessageV1{
				&errdetails.RetryInfo{},
				&errdetails.ErrorInfo{Reason: "QUOTA", Domain: "example.com"},
				category("conflict")}},
		{name: "details of other kinds only", reason: AbortReasonStaleStartTs,
			msg:     "stale-startts: " + legacy,
			details: []protoadapt.MessageV1{&errdetails.RetryInfo{}}},
	}

	// Each site builds the fake server that aborts with err, and runs a transaction into it.
	sites := []struct {
		name string
		run  func(t *testing.T, err error) (*Txn, error)
	}{
		{name: "Commit", run: func(t *testing.T, err error) (*Txn, error) {
			txn := NewDgraphClient(&fakeAlpha{commitErr: err}).NewTxn()
			_, mutateErr := txn.Mutate(context.Background(), setName)
			require.NoError(t, mutateErr)
			requireNoAbort(t, txn)
			return txn, txn.Commit(context.Background())
		}},
		{name: "Mutate with CommitNow", run: func(t *testing.T, err error) (*Txn, error) {
			txn := NewDgraphClient(&fakeAlpha{mutateErr: err}).NewTxn()
			requireNoAbort(t, txn)
			resp, mutateErr := txn.Mutate(context.Background(),
				&api.Mutation{SetNquads: setName.SetNquads, CommitNow: true})
			require.Nil(t, resp)
			return txn, mutateErr
		}},
		{name: "Do", run: func(t *testing.T, err error) (*Txn, error) {
			txn := NewDgraphClient(&fakeAlpha{mutateErr: err}).NewTxn()
			requireNoAbort(t, txn)
			resp, doErr := txn.Do(context.Background(), &api.Request{
				Query:     `{ v as var(func: eq(name, "a")) }`,
				Mutations: []*api.Mutation{setName},
			})
			require.Nil(t, resp)
			return txn, doErr
		}},
	}

	for _, site := range sites {
		for _, m := range messages {
			t.Run(site.name+"/"+m.name, func(t *testing.T) {
				st := status.New(codes.Aborted, m.msg)
				if len(m.details) > 0 {
					var detailErr error
					st, detailErr = st.WithDetails(m.details...)
					require.NoError(t, detailErr)
				}
				txn, err := site.run(t, st.Err())
				requireErrAborted(t, err)

				wantMsg := m.wantMsg
				if wantMsg == "" {
					wantMsg = m.msg
				}
				require.Equal(t, m.reason, txn.AbortReason())
				require.Equal(t, wantMsg, txn.AbortMessage())

				// The transaction is over, and still says why.
				require.True(t, txn.Commit(context.Background()) == ErrFinished)
				_, err = txn.Mutate(context.Background(), setName)
				require.True(t, err == ErrFinished)
				require.Equal(t, m.reason, txn.AbortReason())
				require.Equal(t, wantMsg, txn.AbortMessage())
			})
		}
	}
}

// TestTxnAbortUnreadableDetail checks that a detail which claims to be an ErrorInfo and does not
// decode is passed over: the prefix decides when it is the only detail, and a readable ErrorInfo
// after it still decides.
func TestTxnAbortUnreadableDetail(t *testing.T) {
	const legacy = "Transaction has been aborted. Please retry"
	unreadable := &anypb.Any{
		TypeUrl: "type.googleapis.com/google.rpc.ErrorInfo",
		Value:   []byte{0xff, 0xff, 0xff},
	}
	readable, err := anypb.New(&errdetails.ErrorInfo{Reason: "conflict", Domain: abortErrorInfoDomain})
	require.NoError(t, err)

	cases := []struct {
		name    string
		msg     string
		details []*anypb.Any
		reason  AbortReason
	}{
		{name: "only detail", msg: "stale-startts: " + legacy,
			details: []*anypb.Any{unreadable}, reason: AbortReasonStaleStartTs},
		{name: "before a readable one", msg: "predicate-move: " + legacy,
			details: []*anypb.Any{unreadable, readable}, reason: AbortReasonConflict},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := status.FromProto(&spb.Status{
				Code: int32(codes.Aborted), Message: c.msg, Details: c.details})
			require.Equal(t, c.reason, abortReasonFromStatus(st))

			txn := NewDgraphClient(&fakeAlpha{commitErr: st.Err()}).NewTxn()
			_, err := txn.Mutate(context.Background(), setName)
			require.NoError(t, err)
			requireErrAborted(t, txn.Commit(context.Background()))
			require.Equal(t, c.reason, txn.AbortReason())
			require.Equal(t, c.msg, txn.AbortMessage())
		})
	}
}

// TestTxnNoAbort checks that a reason is recorded exactly when ErrAborted is returned. The
// failures below carry a category prefix in their message to show that the status code, not the
// text, decides.
func TestTxnNoAbort(t *testing.T) {
	ctx := context.Background()

	t.Run("committed", func(t *testing.T) {
		txn := NewDgraphClient(&fakeAlpha{}).NewTxn()
		_, err := txn.Mutate(ctx, setName)
		require.NoError(t, err)
		require.NoError(t, txn.Commit(ctx))
		requireNoAbort(t, txn)
	})

	t.Run("discarded", func(t *testing.T) {
		txn := NewDgraphClient(&fakeAlpha{}).NewTxn()
		_, err := txn.Mutate(ctx, setName)
		require.NoError(t, err)
		require.NoError(t, txn.Discard(ctx))
		requireNoAbort(t, txn)
	})

	unavailable := status.Error(codes.Unavailable, "conflict: not an abort")

	t.Run("commit fails for another reason", func(t *testing.T) {
		txn := NewDgraphClient(&fakeAlpha{commitErr: unavailable}).NewTxn()
		_, err := txn.Mutate(ctx, setName)
		require.NoError(t, err)

		err = txn.Commit(ctx)
		require.True(t, err == unavailable, "want the server's error unchanged, got %v", err)
		require.False(t, errors.Is(err, ErrAborted))
		requireNoAbort(t, txn)
	})

	t.Run("mutation fails for another reason", func(t *testing.T) {
		txn := NewDgraphClient(&fakeAlpha{mutateErr: unavailable}).NewTxn()

		_, err := txn.Mutate(ctx, setName)
		require.True(t, err == unavailable, "want the server's error unchanged, got %v", err)
		require.False(t, errors.Is(err, ErrAborted))
		requireNoAbort(t, txn)
	})

	// Only a request with mutations is reported as ErrAborted, as before this change. A query
	// that fails with an Aborted status keeps its gRPC error, and records nothing.
	t.Run("query fails with an Aborted status", func(t *testing.T) {
		aborted := status.Error(codes.Aborted, "conflict: Transaction has been aborted. Please retry")
		txn := NewDgraphClient(&fakeAlpha{queryErr: aborted}).NewTxn()

		_, err := txn.Query(ctx, `{ q(func: has(name)) { uid } }`)
		require.True(t, err == aborted, "want the server's error unchanged, got %v", err)
		require.Equal(t, codes.Aborted, status.Code(err))
		requireNoAbort(t, txn)
	})
}

// TestAbortReasonsMatchServerTable checks this client's category strings against the server's.
// testdata/abort_reasons.json is a copy of x/abort_reasons.json in dgraph-io/dgraph, which the
// server generates from its category table. Do not edit the copy: replace it with the server's
// file. The test then fails until every category in the file has a constant here, and the other
// way round.
//
// The copy is refreshed by hand, so this test cannot notice that the server's file has moved on.
// A later upgrade is expected to close that gap: dgraph-io/dgraph#9867 moves the reason onto
// TxnContext in api.proto, and if it is an enum there, these values come from generated code.
func TestAbortReasonsMatchServerTable(t *testing.T) {
	raw, err := os.ReadFile("testdata/abort_reasons.json")
	require.NoError(t, err)
	var table struct {
		Domain  string `json:"domain"`
		Unknown struct {
			Category string `json:"category"`
		} `json:"unknown"`
		Categories []struct {
			Category string `json:"category"`
		} `json:"categories"`
	}
	require.NoError(t, json.Unmarshal(raw, &table))
	require.NotEmpty(t, table.Categories)

	want := map[string]bool{table.Unknown.Category: true}
	for _, c := range table.Categories {
		require.False(t, want[c.Category], "%q is in the file twice", c.Category)
		want[c.Category] = true

		// A category in the file is one this client names, in both places it reads it from.
		require.Equal(t, AbortReason(c.Category), knownAbortReason(c.Category))
		require.Equal(t, AbortReason(c.Category), ParseAbortReason(c.Category+": detail"))
	}
	require.Equal(t, string(AbortReasonUnknown), table.Unknown.Category)
	require.Equal(t, AbortReasonUnknown, knownAbortReason(table.Unknown.Category),
		"the unknown value is what this client reports, never a category the server sends")
	require.Equal(t, abortErrorInfoDomain, table.Domain)

	// Every AbortReason constant declared in abort.go, read from the source so that a constant
	// added later cannot be left out of this test.
	file, err := parser.ParseFile(token.NewFileSet(), "abort.go", nil, 0)
	require.NoError(t, err)
	got := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range spec.Names {
			if !strings.HasPrefix(name.Name, "AbortReason") || i >= len(spec.Values) {
				continue
			}
			lit, ok := spec.Values[i].(*ast.BasicLit)
			require.True(t, ok && lit.Kind == token.STRING, "%s is not a string literal", name.Name)
			value, err := strconv.Unquote(lit.Value)
			require.NoError(t, err)
			require.False(t, got[value], "%q is declared twice", value)
			got[value] = true
		}
		return true
	})
	require.Equal(t, want, got, "the AbortReason constants and testdata/abort_reasons.json differ")
}

/*
 * SPDX-FileCopyrightText: © 2017-2025 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package dgo

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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

	messages := []struct {
		name    string
		msg     string // the Aborted status message from the server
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
				txn, err := site.run(t, status.Error(codes.Aborted, m.msg))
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

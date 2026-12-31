/*
 * SPDX-FileCopyrightText: © 2017-2025 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package dgo

import (
	"strings"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/status"
)

// AbortReason is the category of a transaction abort, as reported by the Dgraph server.
//
// The server reports the category twice on the gRPC Aborted status: as the reason of a
// google.rpc.ErrorInfo detail, and as a "<code>: <detail>" prefix on the status message. A
// transaction reads the detail first and falls back to the prefix, which is all an older server
// sends (see abortReasonFromStatus). An absent or unrecognized category yields AbortReasonUnknown,
// so a newer server may introduce categories this client does not name without breaking it.
//
// The values are the server's own strings. TestAbortReasonsMatchServerTable checks them against
// testdata/abort_reasons.json, a copy of the file the server generates from its category table.
type AbortReason string

const (
	// AbortReasonConflict is a write-write conflict with another concurrent transaction; retry with
	// a fresh transaction. The server cannot say which key collided: conflict keys are one-way
	// fingerprints by the time they are compared, so the culprit may be the data key written
	// directly, or an index or count key derived from it. On an @upsert predicate the uid is
	// excluded from the comparison, so any two transactions writing the same value conflict.
	AbortReasonConflict AbortReason = "conflict"
	// AbortReasonPredicateMove means a predicate the transaction touched is being moved between
	// groups and commits on it are blocked, or it finished moving while the transaction was open.
	// Back off, then retry with a fresh transaction once the move completes.
	AbortReasonPredicateMove AbortReason = "predicate-move"
	// AbortReasonStaleStartTs means the transaction's start timestamp is older than the oldest
	// timestamp the server can still validate against. That happens after a Zero leader change, and
	// also when Zero trims its conflict map at a snapshot. Retry with a fresh transaction.
	AbortReasonStaleStartTs AbortReason = "stale-startts"
	// AbortReasonUnknown means no category was reported. This covers aborts from older servers,
	// which do not categorize at all, and aborts a current server declines to categorize because no
	// published category fits: for example a transaction already aborted by a schema change or the
	// idle-transaction reaper, or a predicate no group currently serves. The message from
	// Txn.AbortMessage still explains what happened.
	AbortReasonUnknown AbortReason = "unknown"
)

// ParseAbortReason returns the abort category encoded in a server abort message. For a
// transaction it is the fallback source of the reason, after the ErrorInfo detail. Only the first
// colon delimits the category, since several server messages contain colons in the detail that
// follows. Matching is case-insensitive and ignores surrounding whitespace. A message with no
// recognized prefix returns AbortReasonUnknown.
func ParseAbortReason(msg string) AbortReason {
	code, _, _ := strings.Cut(msg, ":")
	return knownAbortReason(strings.ToLower(strings.TrimSpace(code)))
}

// abortErrorInfoDomain is the domain of the ErrorInfo detail that carries an abort's category. A
// detail with any other domain says nothing about the category and is ignored.
const abortErrorInfoDomain = "dgraph.io"

// abortReasonFromStatus returns the category of a gRPC Aborted status. It looks in two places, in
// this order.
func abortReasonFromStatus(s *status.Status) AbortReason {
	// Primary: the reason the server names in its ErrorInfo detail.
	if reason := abortReasonFromErrorInfo(s); reason != AbortReasonUnknown {
		return reason
	}

	// Fallback: the category prefix on the status message.
	//
	// This is a compatibility feature, not the intended way to read the reason. A future upgrade
	// sends the abort reason across the wire as a typed field (dgraph-io/dgraph#9867), which is a
	// breaking change. This fallback outlives that upgrade for a time, so that a new client still
	// works against a server from before the typed field. It is removed once servers without the
	// typed field are no longer supported. Until then it keeps clients and servers of different
	// versions working together:
	//   - A server older than this client sends no ErrorInfo detail, only the prefix.
	//   - A server newer than this client (servers are often upgraded before clients) may name a
	//     reason in the detail that this client does not recognize, for example a reason spelled
	//     differently. It still sends the prefix, which this client can read.
	// If the prefix names no known category either, the result is AbortReasonUnknown.
	return ParseAbortReason(s.Message())
}

// abortReasonFromErrorInfo is the primary source of the reason: the server's ErrorInfo detail. Its
// reason is the category itself, so nothing is parsed.
//
// It returns AbortReasonUnknown when the status carries no such detail, or carries one whose reason
// this client does not recognize; abortReasonFromStatus then falls back to the message. A detail
// of another domain or another kind is not one, and neither is one that cannot be decoded.
func abortReasonFromErrorInfo(s *status.Status) AbortReason {
	for _, detail := range s.Details() {
		info, ok := detail.(*errdetails.ErrorInfo)
		if !ok || info.GetDomain() != abortErrorInfoDomain {
			continue
		}
		if reason := knownAbortReason(info.GetReason()); reason != AbortReasonUnknown {
			return reason
		}
	}
	return AbortReasonUnknown
}

// knownAbortReason returns code as an AbortReason if it is a category this client names, and
// AbortReasonUnknown otherwise.
func knownAbortReason(code string) AbortReason {
	switch r := AbortReason(code); r {
	case AbortReasonConflict, AbortReasonPredicateMove, AbortReasonStaleStartTs:
		return r
	default:
		return AbortReasonUnknown
	}
}

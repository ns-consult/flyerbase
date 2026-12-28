package dataapi

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
)

const (
	// maxTransactions is the most commits that one GET /v1/transactions
	// answers with.
	maxTransactions = 100
	// enoughWrites ends a page before its limit once it lists this many
	// writes, as each is read from the log by itself.
	enoughWrites = 1000
)

// Transaction is one commit: a batch, a transaction or a write on its own.
type Transaction struct {
	// TransactionID is empty for a write on its own.
	TransactionID string `json:"transactionId"`
	// Size is how many events the commit has.
	Size int `json:"size"`
	// Complete is false if the log no longer has all of them.
	Complete bool               `json:"complete"`
	Time     time.Time          `json:"time"`
	AuthType event.AuthType     `json:"authtype"`
	AuthID   string             `json:"authid"`
	Writes   []TransactionWrite `json:"writes"`
}

// TransactionWrite is one event of a commit, without the document's fields.
type TransactionWrite struct {
	Path    string `json:"path"`
	Version uint64 `json:"version"`
	EventID string `json:"eventId"`
	Type    string `json:"type"`
}

// Transactions are the commits that wrote a document after some version.
type Transactions struct {
	Transactions []Transaction `json:"transactions"`
	// More is true if there are later ones than these.
	More bool `json:"more"`
	// Lost is true if the log may no longer have some commits that wrote the
	// document after that version and before the last one listed.
	Lost bool `json:"lost,omitempty"`
}

// TransactionsAfter lists the commits that wrote the document at path after
// version after (0: from its beginning), oldest first, each with all of its
// writes. It reads the log, not the projection, so it has every write that
// was acknowledged. It returns at most limit commits, and fewer if those
// have very many writes.
func (a *API) TransactionsAfter(ctx context.Context, p Principal, path string, after uint64, limit int) (Transactions, error) {
	out := Transactions{Transactions: []Transaction{}}
	if err := checkDocPath(path); err != nil {
		return out, err
	}
	if limit < 1 || limit > maxTransactions {
		return out, fmt.Errorf("%w: limit must be 1 to %d", ErrBadInput, maxTransactions)
	}
	if !mayListCollections(p) {
		return out, fmt.Errorf("%w: only operators, workloads and admins may list transactions", ErrDenied)
	}
	last, ok := a.logSeq(path, after)
	if !ok {
		return out, fmt.Errorf("%w: after: %d is no version of %s", ErrBadInput, after, path)
	}
	l, err := a.log(path)
	if err != nil {
		return out, err
	}
	for writes := 0; ; {
		st, found, err := l.NextStored(ctx, path, last+1)
		if err != nil || !found {
			return out, err
		}
		if len(out.Transactions) == limit || writes >= enoughWrites {
			out.More = true
			return out, nil
		}
		// Each write names the one before it. If that is behind the last one
		// seen here, it is gone from the log. A write that doesn't name it
		// tells nothing, so something may be gone.
		if !st.AfterKnown || st.After > last {
			out.Lost = true
		}
		all, err := l.Together(ctx, st)
		if err != nil {
			return out, err
		}
		tx := Transaction{
			TransactionID: st.Event.TransactionID, Size: max(st.Event.TransactionSize, 1),
			Time: st.Event.Time, AuthType: st.Event.AuthType, AuthID: st.Event.AuthID,
			Writes: make([]TransactionWrite, len(all)),
		}
		tx.Complete = len(all) == tx.Size
		for i, o := range all {
			doc := strings.TrimPrefix(o.Event.Subject, "documents/")
			tx.Writes[i] = TransactionWrite{Path: doc, Version: a.apiVersion(doc, o.Seq), EventID: o.Event.ID, Type: o.Event.Type}
		}
		out.Transactions = append(out.Transactions, tx)
		writes += len(all)
		last = st.Seq
	}
}

// serveTransactions is GET /v1/transactions?path={path}&after={version}&limit={n}.
func (a *API) serveTransactions(w http.ResponseWriter, r *http.Request) {
	p, err := a.principal(r)
	if err != nil {
		fail(w, err)
		return
	}
	q, limit := r.URL.Query(), maxTransactions
	after, err := strconv.ParseUint(q.Get("after"), 10, 63)
	if err != nil {
		fail(w, fmt.Errorf("%w: after must be a version, or 0 for all", ErrBadInput))
		return
	}
	if s := q.Get("limit"); s != "" {
		if limit, err = strconv.Atoi(s); err != nil {
			fail(w, fmt.Errorf("%w: limit must be 1 to %d", ErrBadInput, maxTransactions))
			return
		}
	}
	out, err := a.TransactionsAfter(r.Context(), p, q.Get("path"), after, limit)
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, out)
}

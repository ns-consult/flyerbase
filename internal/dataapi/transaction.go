package dataapi

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// Transaction returns the commit that wrote this version of the document at
// path, with all of its writes. Like TransactionsAfter it reads the log, and
// not the projection.
func (a *API) Transaction(ctx context.Context, p Principal, path string, version uint64) (Transaction, error) {
	if err := maySeeTransactions(p); err != nil {
		return Transaction{}, err
	}
	if err := checkDocPath(path); err != nil {
		return Transaction{}, err
	}
	if version == 0 {
		return Transaction{}, fmt.Errorf("%w: no document has a version 0", ErrBadInput)
	}
	gone := fmt.Errorf("%w: the log has no version %d of %s", ErrNotFound, version, path)
	seq, ok := a.logSeq(path, version)
	if !ok {
		return Transaction{}, gone
	}
	l, err := a.log(path)
	if err != nil {
		return Transaction{}, err
	}
	st, found, err := l.NextStored(ctx, path, seq)
	if err != nil {
		return Transaction{}, err
	}
	if !found || st.Seq != seq {
		return Transaction{}, gone
	}
	all, err := l.Together(ctx, st)
	if err != nil {
		return Transaction{}, err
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
	return tx, nil
}

func maySeeTransactions(p Principal) error {
	if !mayListCollections(p) {
		return fmt.Errorf("%w: only operators, workloads and admins may see transactions", ErrDenied)
	}
	return nil
}

// oneTransaction serves GET /v1/transactions?path={path}&version={version}, and
// leaves every other request to next. Its answer comes from the log alone, so
// it doesn't need a projection that is awake.
func (a *API) oneTransaction(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/transactions" || !r.URL.Query().Has("version") {
			next.ServeHTTP(w, r)
			return
		}
		p, err := a.principal(r)
		if err != nil {
			fail(w, err)
			return
		}
		if err := maySeeTransactions(p); err != nil {
			fail(w, err)
			return
		}
		q := r.URL.Query()
		version, err := strconv.ParseUint(q.Get("version"), 10, 63)
		if err != nil || q.Has("after") || q.Has("limit") {
			fail(w, fmt.Errorf("%w: version must be one of the document's versions, and goes without after and limit", ErrBadInput))
			return
		}
		tx, err := a.Transaction(r.Context(), p, q.Get("path"), version)
		if err != nil {
			fail(w, err)
			return
		}
		reply(w, http.StatusOK, tx)
	})
}

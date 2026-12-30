package storage

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// firebaseItem is a file in a listing as Firebase's SDK reads it.
type firebaseItem struct {
	Name   string `json:"name"`
	Bucket string `json:"bucket"`
}

type firebaseListing struct {
	Prefixes      []string       `json:"prefixes"`
	Items         []firebaseItem `json:"items"`
	NextPageToken string         `json:"nextPageToken,omitempty"`
}

// firebaseList answers the SDK's list and listAll with a page of List.
func (a *API) firebaseList(w http.ResponseWriter, r *http.Request, sdkBucket, bucket string) {
	p, err := a.Auth.Principal(asBearer(r))
	if err != nil {
		firebaseError(w, err)
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		failFirebase(w, http.StatusBadRequest, "The query can't be read.")
		return
	}
	folder := q.Get("prefix")
	opts := ListOptions{PageSize: MaxPageSize, PageToken: q.Get("pageToken")}
	if q.Has("maxResults") {
		opts.PageSize, err = strconv.Atoi(q.Get("maxResults"))
	}
	switch {
	case q.Get("delimiter") != "/":
		failFirebase(w, http.StatusBadRequest, "The delimiter has to be a slash. Other listings aren't supported.")
		return
	case folder != "" && !strings.HasSuffix(folder, "/"):
		failFirebase(w, http.StatusBadRequest, "The prefix has to be empty or end in a slash.")
		return
	case err != nil || opts.PageSize < 1 || opts.PageSize > MaxPageSize:
		failFirebase(w, http.StatusBadRequest, "maxResults has to be a number from 1 to "+strconv.Itoa(MaxPageSize)+".")
		return
	}
	l, err := a.List(r.Context(), p, bucket, folder, opts)
	if errors.Is(err, ErrBadInput) {
		failFirebase(w, http.StatusBadRequest, "The prefix isn't the name of a folder, or the pageToken isn't from a listing of it.")
		return
	}
	if err != nil {
		firebaseError(w, err)
		return
	}
	out := firebaseListing{Prefixes: []string{}, Items: []firebaseItem{}, NextPageToken: l.NextPageToken}
	for _, f := range l.Folders {
		out.Prefixes = append(out.Prefixes, f+"/")
	}
	for _, f := range l.Files {
		out.Items = append(out.Items, firebaseItem{Name: f.Name, Bucket: sdkBucket})
	}
	slices.Sort(out.Prefixes)
	reply(w, http.StatusOK, out)
}

// firebaseDelete answers the SDK's deleteObject. The name is as it is in the path.
func (a *API) firebaseDelete(w http.ResponseWriter, r *http.Request, bucket, escaped string) {
	p, err := a.Auth.Principal(asBearer(r))
	if err != nil {
		firebaseError(w, err)
		return
	}
	name, err := url.PathUnescape(escaped)
	if err != nil {
		failFirebase(w, http.StatusBadRequest, "The file's name isn't valid.")
		return
	}
	if _, err := a.Delete(r.Context(), p, bucket, name); err != nil {
		firebaseError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

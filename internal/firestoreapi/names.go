package firestoreapi

import (
	"regexp"
	"slices"
	"strings"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// DefaultDatabase is the database id the SDKs use unless told otherwise.
const DefaultDatabase = "(default)"

// check refuses a request for a database this endpoint doesn't serve, and
// names that hold an id Firestore reserves. db may be a database or any name
// in it; names must be in the same database.
//
// An endpoint serves one Flyerbase database. Without this an app that uses
// two Firestore databases would see one's documents in the other.
func (s *server) check(db string, names ...string) error {
	id := databaseID(db)
	if id != "" && id != s.database {
		return status.Errorf(codes.NotFound, "The database %s does not exist: this endpoint serves %s", id, s.database)
	}
	for _, n := range names {
		if nid := databaseID(n); nid != "" && nid != s.database {
			return status.Errorf(codes.InvalidArgument, "%s is not in database %s", n, s.database)
		}
		if err := checkIDs(relPath(n)); err != nil {
			return err
		}
	}
	return nil
}

// databaseID is d in projects/{p}/databases/{d}/..., or "" for a name that
// has none.
func databaseID(name string) string {
	_, after, _ := strings.Cut(name, "/databases/")
	id, _, _ := strings.Cut(after, "/")
	return id
}

// numericID is how Firestore spells a document id that is a number, from
// databases that began in Datastore. Here it is an id like any other.
var numericID = regexp.MustCompile(`^__id-?[0-9]+__$`)

// reservedID reports whether a collection id is one Firestore keeps for
// itself: __anything__.
func reservedID(id string) bool {
	return len(id) >= 4 && strings.HasPrefix(id, "__") && strings.HasSuffix(id, "__")
}

// checkIDs refuses a path that holds a reserved id.
func checkIDs(path string) error {
	for i, id := range strings.Split(path, "/") {
		if reservedID(id) && (i%2 == 0 || !numericID.MatchString(id)) {
			return status.Errorf(codes.InvalidArgument, "Resource id %q is invalid because it is reserved.", id)
		}
	}
	return nil
}

// checkWrites checks every document a commit names.
func (s *server) checkWrites(db string, writes []*pb.Write) error {
	names := make([]string, 0, len(writes))
	for _, w := range writes {
		switch op := w.GetOperation().(type) {
		case *pb.Write_Update:
			names = append(names, op.Update.GetName())
		case *pb.Write_Delete:
			names = append(names, op.Delete)
		case nil:
			if n, ok := verifyName(w); ok {
				names = append(names, n)
			}
		}
	}
	return s.check(db, slices.Compact(names)...)
}

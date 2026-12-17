package relations

import (
	"context"
	"strings"

	"github.com/cedar-policy/cedar-go/types"
)

// Edge says that a Cedar entity of type From gets, as parents, every OpenFGA
// object of FGAType on which it has Relation, as Cedar entities of type To.
// Example: {From: "User", FGAUser: "user", Relation: "member", FGAType: "team", To: "Team"}
// makes `principal in Team::"eng"` true for members of team:eng, including
// members of nested teams.
type Edge struct {
	From     string
	FGAUser  string
	Relation string
	FGAType  string
	To       string
}

// ParentSource implements rules.ParentSource from OpenFGA.
type ParentSource struct {
	Client *Client
	Edges  []Edge
}

// Parents implements rules.ParentSource.
func (s ParentSource) Parents(ctx context.Context, uid types.EntityUID) ([]types.EntityUID, error) {
	var out []types.EntityUID
	for _, e := range s.Edges {
		if string(uid.Type) != e.From {
			continue
		}
		objs, err := s.Client.ListObjects(ctx, e.FGAUser+":"+string(uid.ID), e.Relation, e.FGAType)
		if err != nil {
			return nil, err
		}
		for _, o := range objs {
			_, id, _ := strings.Cut(o, ":")
			out = append(out, types.NewEntityUID(types.EntityType(e.To), types.String(id)))
		}
	}
	return out, nil
}

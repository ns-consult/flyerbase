package modelgw

import (
	"context"
	"errors"
	"sync"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// Script is a fake provider for tests and offline demos: Reply decides
// each turn from the request. It never calls out.
type Script struct {
	Reply func(r Request) (Response, error)

	mu    sync.Mutex
	Calls []Request
}

// Complete implements Provider.
func (s *Script) Complete(_ context.Context, m v1alpha1.ModelSpec, r Request) (Response, error) {
	s.mu.Lock()
	s.Calls = append(s.Calls, r)
	s.mu.Unlock()
	if s.Reply == nil {
		return Response{}, errors.New("fake provider has no script")
	}
	res, err := s.Reply(r)
	if res.Model == "" {
		res.Model = m.Model
	}
	return res, err
}

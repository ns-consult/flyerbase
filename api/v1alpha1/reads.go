package v1alpha1

import (
	"errors"
	"fmt"

	"github.com/ns-consult/flyerbase/docs/schemas"
)

// CheckReads checks consumer declarations against the event schemas
// (schemas.CheckReads) and joins every failure into one error.
func CheckReads(reads []EventRead) error {
	var errs []error
	for i, r := range reads {
		if err := schemas.CheckReads(r.Type, r.Fields); err != nil {
			errs = append(errs, fmt.Errorf("reads[%d]: %w", i, err))
		}
	}
	return errors.Join(errs...)
}

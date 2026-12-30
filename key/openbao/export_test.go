package openbao

import "time"

// AssociatedData is associatedData for the test that fixes its bytes.
var AssociatedData = associatedData

// SetNow replaces the clock of the sign-in.
func (s *Service) SetNow(now func() time.Time) { s.bao.now = now }

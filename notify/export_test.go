package notify

import "context"

// RunDue is one tick of Run, with the sends it started done.
func (s *Service) RunDue(ctx context.Context) {
	s.runDue(ctx)
	s.notices.Wait()
}

// Tick is one tick of Run, which does not wait for what it sends.
func (s *Service) Tick(ctx context.Context) { s.runDue(ctx) }

// Settle waits for the sends of the ticks.
func (s *Service) Settle() { s.notices.Wait() }

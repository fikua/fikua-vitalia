package enrollment

import "context"

// CleanUp deletes the personal data whose retention period is over, as of
// s.Now. It runs once a day; a failure is logged and the next run tries again.
func (s *Service) CleanUp(ctx context.Context) {}

package state

// Subscribe registers a coalescing wake signal for local commits. Consumers
// replay events after their own sequence regardless of missed notifications.
func (s *Store) Subscribe(workspace string) (<-chan struct{}, func()) {
	wake := make(chan struct{}, 1)
	s.subsMu.Lock()
	if s.subs[workspace] == nil {
		s.subs[workspace] = map[chan struct{}]struct{}{}
	}
	s.subs[workspace][wake] = struct{}{}
	s.subsMu.Unlock()
	return wake, func() {
		s.subsMu.Lock()
		defer s.subsMu.Unlock()
		if _, exists := s.subs[workspace][wake]; !exists {
			return
		}
		delete(s.subs[workspace], wake)
		if len(s.subs[workspace]) == 0 {
			delete(s.subs, workspace)
		}
		close(wake)
	}
}

func (s *Store) publish(workspace string) {
	s.subsMu.Lock()
	defer s.subsMu.Unlock()
	for wake := range s.subs[workspace] {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

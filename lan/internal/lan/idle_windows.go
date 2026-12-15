//go:build windows && amd64

package lan

import "time"

const pauseVideoFeature = "minimize-pause-v1"

// Do not advertise warm-idle-v1 from the new controller: a 4.13 host uses it
// to enable irregular update-driven capture, independently of minimize state.
// A new host still accepts the old feature for an older controller's F7/UI.
func backgroundFeatureFor(features []string) string {
	if hasFeature(features, minimizeFeature) {
		return minimizeFeature
	}
	if hasFeature(features, warmIdleFeature) {
		return warmIdleFeature
	}
	return ""
}

func controllerSessionFeatures() []string {
	return []string{screenSwitchFeature, minimizeFeature, directoryFeature, repairResyncFeature, pauseVideoFeature}
}

func (s *hostSession) videoKeepaliveLoop() {
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-tick.C:
			if s.tcp.Load() {
				return // Video transport never automatically returns from TCP to UDP.
			}
			if !s.minimized.Load() {
				continue // Foreground continuous video provides its own UDP liveness.
			}
			s.mu.Lock()
			peer := s.peer
			s.mu.Unlock()
			if peer != nil {
				// Empty authenticated datagram: no decoder work and no frame ID consumed.
				// During a negotiated pause the old reference chain and its
				// retransmission cache are retired. No picture is outstanding.
				frame := s.lastSentFrame.Load()
				if s.videoPaused.Load() {
					frame = 0
				}
				b := s.tx.seal(fragment{kind: packetKeepalive, frame: frame})
				// sendFrames leaves a short socket-wide deadline behind. Refresh
				// it even when there have been no pictures for several seconds.
				s.writeAuxUDP(b, peer, true)
			}
		}
	}
}

func (s *hostSession) setViewerMinimized(minimized bool) {
	if s.minimized.Swap(minimized) == minimized {
		return
	}
	if !minimized {
		s.refineResumes.Add(1)
	}
	// The short-minimize path only wakes the repair sampler on restore.
	select {
	case s.refineWake <- struct{}{}:
	default:
	}
}

// The control reader serializes viewer-state messages. A pause invalidates
// the old screen generation even if the desktop dimensions stay the same.
// Releases are allowed, but clicks against the frozen image are not.
func (s *hostSession) applyViewerState(m message) {
	if !s.warmIdle || m.Minimized == nil {
		return
	}
	pause := s.canPause && *m.Minimized && m.PauseVideo
	if pause != s.videoPaused.Load() {
		s.inputMu.Lock()
		if pause {
			s.videoPaused.Store(true)
			if s.input != nil {
				s.input.release()
			}
			s.configMu.Lock()
			s.screenGeneration++
			s.screenReady.Store(0)
			s.configMu.Unlock()
		}
		// Publish the restart generation before waking a paused encoder.
		// A stale wake racing a fast restore must not restart it twice.
		s.recovery.change()
		if !pause {
			s.videoPaused.Store(false)
		}
		s.inputMu.Unlock()
		if pause {
			s.mu.Lock()
			clear(s.cache)
			s.cacheBytes = 0
			s.mu.Unlock()
		}
		s.signalRestart()
	}
	s.setViewerMinimized(*m.Minimized)
}

func (s *controllerSession) setViewerMinimized(minimized bool) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	now := time.Now()
	if s.viewerMinimized.Swap(minimized) != minimized {
		s.minimizedAt = time.Time{}
		if minimized {
			s.minimizedAt = now
		}
	}
	s.sendViewerStateLocked(now)
}

func (s *controllerSession) sendViewerState() {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.sendViewerStateLocked(time.Now())
}

// Reuse the existing once-per-second status heartbeat. Serialize it with
// WM_SIZE so an older timed pause cannot overtake an immediate restore.
func (s *controllerSession) sendViewerStateLocked(now time.Time) {
	if backgroundFeatureFor(s.welcome.Features) != "" {
		minimized := s.viewerMinimized.Load()
		pause := minimized && s.pauseAfter > 0 && !s.minimizedAt.IsZero() &&
			now.Sub(s.minimizedAt) >= s.pauseAfter && hasFeature(s.welcome.Features, pauseVideoFeature)
		s.enqueue(message{Type: "viewer-state", Minimized: &minimized, PauseVideo: pause})
	}
}

func (v *viewer) setMinimized(minimized bool) {
	if v.minimized.Swap(minimized) == minimized {
		return
	}
	v.pipeline.resetCadence()
	if v.onMinimized != nil {
		v.onMinimized(minimized)
	}
}

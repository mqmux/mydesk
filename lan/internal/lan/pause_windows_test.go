//go:build windows && amd64

package lan

import (
	"context"
	"crypto/tls"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestPauseOnlyAfterContinuousMinimize(t *testing.T) {
	for _, supported := range []bool{false, true} {
		s := &controllerSession{ctx: context.Background(), commands: make(chan message, 8), pauseAfter: 30 * time.Second}
		s.welcome.Features = []string{minimizeFeature}
		if supported {
			s.welcome.Features = append(s.welcome.Features, pauseVideoFeature)
		}
		s.setViewerMinimized(true)
		start := s.minimizedAt
		s.sendViewerStateLocked(start.Add(29 * time.Second))
		s.sendViewerStateLocked(start.Add(30 * time.Second))
		s.setViewerMinimized(false)
		s.sendViewerStateLocked(start.Add(time.Hour))
		s.setViewerMinimized(true)
		s.pauseAfter = 0
		s.sendViewerStateLocked(start.Add(time.Hour))
		for i, minimized := range []bool{true, true, true, false, false, true, true} {
			m := <-s.commands
			if m.Type != "viewer-state" || m.Minimized == nil || *m.Minimized != minimized || m.PauseVideo != (supported && i == 2) {
				t.Fatalf("transition %d supported=%v: %+v", i, supported, m)
			}
		}
	}
}

func TestPauseProtectsOldInputAndRepeatedState(t *testing.T) {
	yes, no := true, false
	area := desktop{width: 320, height: 180}
	s := &hostSession{warmIdle: true, canPause: true, screenSwitch: true, screenGeneration: 7, input: newInputState(area), restart: make(chan struct{}, 1)}
	s.screenReady.Store(7)
	s.cache = map[uint64]cachedFrame{1: {bytes: 1024}}
	s.cacheBytes = 1024
	injected := 0
	s.input.virtualBounds = func() desktop { return area }
	s.input.inject = func(winInput) error { injected++; return nil }
	send := func(gen uint64) {
		t.Helper()
		if err := s.applyRemoteInput(message{Type: "input", ScreenGeneration: gen, Input: inputEvent{Kind: "down"}}); err != nil {
			t.Fatal(err)
		}
	}
	send(7)
	for i := 0; i < 3; i++ {
		s.applyViewerState(message{Minimized: &yes, PauseVideo: true})
		send(7)
	}
	if injected != 2 || len(s.input.buttons) != 0 || s.screenGeneration != 8 || !s.videoPaused.Load() {
		t.Fatal("held button or stale input leaked across pause", injected, s.screenGeneration)
	}
	if len(s.cache) != 0 || s.cacheBytes != 0 {
		t.Fatal("retained obsolete video datagrams during long pause")
	}
	s.applyViewerState(message{Minimized: &no})
	send(7)
	send(8)
	if injected != 2 {
		t.Fatal("accepted click before fresh picture")
	}
	s.screenReady.Store(8)
	send(7)
	send(8)
	if injected != 3 || s.videoPaused.Load() {
		t.Fatal("wrong input generation after resume")
	}
}

func TestRetryReadyAfterControlQueuePressure(t *testing.T) {
	s := &controllerSession{ctx: context.Background(), commands: make(chan message, 1)}
	s.enqueue(message{Type: "ping"})
	s.screenPictureReady(3)
	s.screenPictureReady(4)
	if !s.retryReady.Swap(false) {
		t.Fatal("lost retry request")
	}
	<-s.commands
	s.notifyScreenReady()
	select {
	case m := <-s.commands:
		if m.Type != "screen-ready" || m.ScreenGeneration != 4 || s.retryReady.Load() {
			t.Fatal("wrong generation", m)
		}
	default:
		t.Fatal("acknowledgement lost")
	}
}

func TestRepairPriorityDuringRemoteDrag(t *testing.T) {
	area := desktop{width: 320, height: 180}
	s := &hostSession{input: newInputState(area)}
	s.input.virtualBounds = func() desktop { return area }
	s.input.inject = func(winInput) error { return nil }
	send := func(kind string) {
		t.Helper()
		if err := s.applyRemoteInput(message{Input: inputEvent{Kind: kind, Button: 0, X: 15, Y: 20, Delta: 120}}); err != nil {
			t.Fatal(err)
		}
	}
	send("move")
	if s.deferRepair(time.Now()) {
		t.Fatal("hover must not defer repair")
	}
	send("down")
	send("move")
	drag := time.Unix(0, s.lastDragOrWheel.Load())
	send("up")
	if drag.UnixNano() == 0 || !s.deferRepair(drag.Add(time.Millisecond)) || s.deferRepair(drag.Add(125*time.Millisecond)) {
		t.Fatal("wrong drag grace")
	}
	s.lastDragOrWheel.Store(0)
	send("wheel")
	if !s.deferRepair(time.Now()) {
		t.Fatal("scroll did not defer repair")
	}
	s.lastDragOrWheel.Store(0)
	s.videoBusy.Store(true)
	if s.deferRepair(time.Now()) {
		t.Fatal("independent UDP stream blocked repair")
	}
	s.tcp.Store(true)
	if !s.deferRepair(time.Now()) {
		t.Fatal("TCP video needs priority")
	}
}

// Both LAN endpoints run inside this test process. This counter excludes
// the external FFmpeg process, any GPU work and system-wide CPU activity.
func measureMinimizedVideo(t *testing.T, label string, host *hostSession, s *controllerSession) {
	t.Helper()
	process, err := syscall.GetCurrentProcess()
	if err != nil {
		t.Fatal(err)
	}
	cpu := func() time.Duration {
		var created, exited, kernel, user syscall.Filetime
		if err := syscall.GetProcessTimes(process, &created, &exited, &kernel, &user); err != nil {
			t.Fatal(err)
		}
		ticks := func(v syscall.Filetime) uint64 { return uint64(v.HighDateTime)<<32 | uint64(v.LowDateTime) }
		return time.Duration(ticks(kernel)+ticks(user)) * 100 * time.Nanosecond
	}
	sent, decoded, start, used := host.sent.Load(), s.decoded.Load(), time.Now(), cpu()
	time.Sleep(2 * time.Second)
	t.Logf("minimized %s: interval=%v, endpoint CPU=%v, sent=%d decoded=%d", label, time.Since(start), cpu()-used, host.sent.Load()-sent, s.decoded.Load()-decoded)
}

func TestPauseAndResumeVideo(t *testing.T) {
	for _, kind := range []string{"jpeg-udp", "jpeg-tcp", "gpu-udp", "gpu-tcp"} {
		t.Run(kind, func(t *testing.T) {
			gpu := kind == "gpu-udp" || kind == "gpu-tcp"
			tcp := kind == "gpu-tcp" || kind == "jpeg-tcp"
			if gpu && (os.Getenv("MYDESK_LAN_MEDIA_TEST") != "1" || os.Getenv("MYDESK_LAN_GPU_TEST") != "1") {
				t.Skip("real FFmpeg and Media Foundation opt-in")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cfg, err := ephemeralTLS()
			if err != nil {
				t.Fatal(err)
			}
			ln, err := tls.Listen("tcp4", "127.0.0.1:0", cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			clip := &fakeClipboard{}
			clip.copy("text", []byte("in-memory pause test"))
			h := &host{code: "pause-test", clipStore: clip, queueGrace: true, udpSmoothing: true, cfg: videoConfig{source: "test", encoder: "jpeg", quality: 100, fps: 60, area: desktop{width: 320, height: 180}}}
			if gpu {
				h.cfg.ffmpeg, _ = filepath.Abs(filepath.Join("..", "..", "runtime", "ffmpeg.exe"))
				h.cfg.encoder, h.cfg.capture = "auto", "auto"
				h.cfg.area = desktop{width: 1920, height: 1080}
			}
			go func() {
				for {
					c, e := ln.Accept()
					if e != nil {
						return
					}
					go h.accept(ctx, c.(*tls.Conn), false)
				}
			}()
			s, err := connectController(ctx, cancel, ln.Addr().String(), h.code, 60, "", false, net.IPv4(127, 0, 0, 1))
			if err != nil {
				t.Fatal(err)
			}
			defer s.close()
			s.gpuDecode = "auto"
			s.view = &viewer{width: s.welcome.Width, height: s.welcome.Height}
			s.pauseAfter = 50 * time.Millisecond
			if gpu && !tcp {
				s.pauseAfter = 2700 * time.Millisecond
			}
			if err := s.start(tcp, false); err != nil {
				t.Fatal(err)
			}
			h.mu.Lock()
			host := h.session
			h.mu.Unlock()
			waitJPEG(t, func() bool { return host.screenReady.Load() == 1 && s.decoded.Load() >= 8 })
			epoch := host.epoch.Load()
			pool := func() *sharedGPUPool {
				s.view.mu.Lock()
				defer s.view.mu.Unlock()
				if f := s.view.frames.latest; f != nil && f.native != nil {
					return f.native.(*gpuDisplayFrame).pool
				}
				return nil
			}
			beforePool := pool()
			s.view.setMinimized(true)
			if gpu && !tcp {
				waitJPEG(t, func() bool { return host.minimized.Load() })
				time.Sleep(200 * time.Millisecond)
				measureMinimizedVideo(t, "warm", host, s)
				if host.videoPaused.Load() {
					t.Fatal("unexpected early video pause")
				}
			}
			s.stateMu.Lock()
			startMinimized := s.minimizedAt
			s.stateMu.Unlock()
			time.Sleep(time.Until(startMinimized.Add(s.pauseAfter + 10*time.Millisecond)))
			s.sendViewerState()
			waitJPEG(t, func() bool { return host.videoPaused.Load() })
			time.Sleep(200 * time.Millisecond)
			before, sent := s.decoded.Load(), host.sent.Load()
			if got, err := s.getClipboard(ctx, ""); err != nil || string(got.Data) != "in-memory pause test" {
				t.Fatal("paused clipboard", err)
			}
			if _, err := s.remoteList(ctx, t.TempDir()); err != nil {
				t.Fatal("paused file list", err)
			}
			if !tcp {
				if gpu {
					measureMinimizedVideo(t, "paused", host, s)
				} else {
					time.Sleep(2 * time.Second)
				}
				time.Sleep(300 * time.Millisecond)
			} else {
				time.Sleep(300 * time.Millisecond)
			}
			if s.decoded.Load() != before || host.sent.Load() != sent || host.epoch.Load() != epoch || s.transport.Load() != tcp {
				t.Fatal("background video continued, fallback or duplicate pause")
			}
			start := time.Now()
			s.view.setMinimized(false)
			waitJPEG(t, func() bool { return host.screenReady.Load() == 2 && s.decoded.Load() > before })
			t.Logf("paused frames=0, restore to decoded picture + host acknowledgement: %v", time.Since(start))
			waitJPEG(t, func() bool { return s.decoded.Load() >= before+10 })
			if s.ctx.Err() != nil || host.epoch.Load() != epoch+1 || s.transport.Load() != tcp || (gpu && (beforePool == nil || pool() != beforePool)) {
				t.Fatal("unexpected restart or fallback", epoch, host.epoch.Load(), s.transport.Load(), s.ctx.Err(), "drops/decoder pressure/key request", s.dropped.Load(), s.decodePressure.Load(), s.lastKeyRequest.Load())
			}
		})
	}
}

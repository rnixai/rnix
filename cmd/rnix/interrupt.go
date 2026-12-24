package main

import (
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/ipc"
)

// processInterrupter stops the daemon-side processes a foreground command is
// waiting for. The daemon runs them on their own, so ending the CLI alone leaves
// them working.
type processInterrupter struct {
	kill func(types.PID)

	mu          sync.Mutex
	pids        map[types.PID]struct{}
	interrupted bool
}

func newProcessInterrupter(socketPath string) *processInterrupter {
	return &processInterrupter{
		pids: make(map[types.PID]struct{}),
		kill: func(pid types.PID) {
			client, err := ipc.DialTimeout(socketPath, 2*time.Second)
			if err != nil {
				return
			}
			defer client.Close()
			_ = client.Kill(pid, types.SIGTERM, types.KillOriginOSSignal)
		},
	}
}

// Track registers a running process. If the user has already interrupted, the
// process is stopped at once.
func (p *processInterrupter) Track(pid types.PID) {
	p.mu.Lock()
	_, known := p.pids[pid]
	p.pids[pid] = struct{}{}
	stop := p.interrupted && !known
	p.mu.Unlock()
	if stop {
		p.kill(pid)
	}
}

// Done unregisters a process that has ended.
func (p *processInterrupter) Done(pid types.PID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.pids, pid)
}

// Interrupt stops every tracked process and every one tracked later.
func (p *processInterrupter) Interrupt() {
	p.mu.Lock()
	p.interrupted = true
	pids := make([]types.PID, 0, len(p.pids))
	for pid := range p.pids {
		pids = append(pids, pid)
	}
	p.mu.Unlock()

	var wg sync.WaitGroup
	for _, pid := range pids {
		wg.Go(func() { p.kill(pid) })
	}
	wg.Wait()
}

// Interrupted reports whether the user has asked to stop.
func (p *processInterrupter) Interrupted() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.interrupted
}

// watchInterrupts runs onFirst on the first Ctrl-C (or SIGTERM) and force-exits
// on the second, however much later it comes. beforeForce may be nil. The
// returned function ends the watch.
func watchInterrupts(onFirst, beforeForce func()) (stop func()) {
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		select {
		case <-sigCh:
		case <-done:
			return
		}
		go onFirst() // may wait for the daemon; the second signal must still work
		select {
		case <-sigCh:
		case <-done:
			return
		}
		if beforeForce != nil {
			beforeForce()
		}
		forceExitFunc(130)
	}()
	return sync.OnceFunc(func() {
		signal.Stop(sigCh)
		close(done)
	})
}

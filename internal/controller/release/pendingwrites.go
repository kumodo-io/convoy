/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package release

import (
	"sync"
	"time"
)

// pendingWriteTTL limits the wait for the informer event of a write. The event is
// missing when a relist gives only the latest state. That state is newer than the
// write, so a reconcile after the TTL uses current data.
const pendingWriteTTL = 5 * time.Second

// pendingWrites keeps, per Release key, the resourceVersion of the last status write
// of the controller until the informer cache shows it. Until then the cache can hold
// an older object, also one with the write of another field manager. A reconcile on
// it computes the status from old data and can repeat a handled /sync or force request.
type pendingWrites struct {
	mu     sync.Mutex
	writes map[string]pendingWrite
}

type pendingWrite struct {
	rv string
	at time.Time
}

func newPendingWrites() *pendingWrites { return &pendingWrites{writes: make(map[string]pendingWrite)} }

// record keeps rv as the version that the cache must show for key.
func (p *pendingWrites) record(key, rv string, at time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.writes[key] = pendingWrite{rv: rv, at: at}
}

// observed forgets key when the cache shows rv, the version of the write.
func (p *pendingWrites) observed(key, rv string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if w, ok := p.writes[key]; ok && w.rv == rv {
		delete(p.writes, key)
	}
}

// pending reports whether the cache does not show the last write for key yet. A write
// older than pendingWriteTTL is not pending.
func (p *pendingWrites) pending(key string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	w, ok := p.writes[key]
	if !ok {
		return false
	}
	if now.Sub(w.at) > pendingWriteTTL {
		delete(p.writes, key)
		return false
	}
	return true
}

// forget drops the write of key.
func (p *pendingWrites) forget(key string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.writes, key)
}

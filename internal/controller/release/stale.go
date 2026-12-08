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
	"slices"
	"sync"
)

// staleVersions keeps, per Release key, the resourceVersions that the last status write
// of the controller replaced. The informer cache can still hold one of them for a short
// time after the write. A reconcile on such an object computes the status from old data
// and can repeat a handled /sync or force request.
type staleVersions struct {
	mu  sync.Mutex
	rvs map[string][]string
}

func newStaleVersions() *staleVersions { return &staleVersions{rvs: make(map[string][]string)} }

// record keeps the versions that a write replaced. A write that kept the version
// changed nothing, so record keeps nothing.
func (s *staleVersions) record(key, written string, replaced ...string) {
	var kept []string
	for _, rv := range replaced {
		if rv != written && !slices.Contains(kept, rv) {
			kept = append(kept, rv)
		}
	}
	if len(kept) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rvs[key] = kept
}

// stale reports whether rv is a version that the last write replaced. When rv is not,
// the cache holds the write or a newer version, so stale forgets the key.
func (s *staleVersions) stale(key, rv string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	rvs, ok := s.rvs[key]
	if !ok {
		return false
	}
	if slices.Contains(rvs, rv) {
		return true
	}
	delete(s.rvs, key)
	return false
}

// forget drops the versions of key.
func (s *staleVersions) forget(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rvs, key)
}

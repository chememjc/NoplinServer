// Package authcost bounds concurrent bcrypt work so a distributed login spray
// cannot pin every CPU core. Login paths (web and API) share one process-wide
// pool.
package authcost

import (
	"sync"

	"golang.org/x/crypto/bcrypt"
)

// DefaultConcurrency is used when config omits or sets a non-positive value.
const DefaultConcurrency = 4

var (
	mu   sync.Mutex
	sem  chan struct{}
	once sync.Once
)

// Configure sets the process-wide bcrypt concurrency. Safe to call once at
// boot; later calls with a different n are ignored after the first Configure
// or first use (first wins).
func Configure(n int) {
	if n <= 0 {
		n = DefaultConcurrency
	}
	mu.Lock()
	defer mu.Unlock()
	if sem != nil {
		return
	}
	sem = make(chan struct{}, n)
}

func acquire() {
	once.Do(func() {
		mu.Lock()
		if sem == nil {
			sem = make(chan struct{}, DefaultConcurrency)
		}
		mu.Unlock()
	})
	sem <- struct{}{}
}

func release() { <-sem }

// Compare is bcrypt.CompareHashAndPassword under the concurrency pool.
func Compare(hash, password []byte) error {
	acquire()
	defer release()
	return bcrypt.CompareHashAndPassword(hash, password)
}

// Generate is bcrypt.GenerateFromPassword under the concurrency pool.
func Generate(password []byte, cost int) ([]byte, error) {
	acquire()
	defer release()
	return bcrypt.GenerateFromPassword(password, cost)
}

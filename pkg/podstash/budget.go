package podstash

import (
	"errors"
	"math"
	"sync"

	"golang.org/x/sys/unix"
)

const (
	maxEpisodeBytes int64 = 2 << 30
	maxCoverBytes   int64 = 5 << 20
	maxPassBytes    int64 = 4 << 30
	maxPassAttempts       = 100
)

var errBudget = errors.New("acquisition resource budget exhausted")

type diskSpace func() (available, capacity int64, err error)

type passBudget struct {
	mu                                   sync.Mutex
	used, transferReserved, diskReserved int64
	attempts                             int
	space                                diskSpace
}

func newPassBudget(dataDir string) *passBudget {
	return &passBudget{space: func() (int64, int64, error) {
		d, err := openArchiveDir(dataDir)
		if err != nil {
			return 0, 0, errBudget
		}
		defer d.Close()
		var fs unix.Statfs_t
		if unix.Fstatfs(int(d.Fd()), &fs) != nil || fs.Bsize <= 0 || fs.Blocks > math.MaxInt64/uint64(fs.Bsize) || fs.Bavail > fs.Blocks {
			return 0, 0, errBudget
		}
		return int64(fs.Bavail) * fs.Bsize, int64(fs.Blocks) * fs.Bsize, nil
	}}
}

func (b *passBudget) attempt() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.attempts >= maxPassAttempts {
		return false
	}
	b.attempts++
	return true
}

func (b *passBudget) reserveDisk(n int64) (func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	avail, total, err := b.space()
	if err != nil || n <= 0 || avail < 0 || total < avail {
		return nil, errBudget
	}
	floor := max(maxEpisodeBytes, total/20)
	if avail < floor || b.diskReserved > avail-floor || n > avail-floor-b.diskReserved {
		return nil, errBudget
	}
	b.diskReserved += n
	var once sync.Once
	return func() { once.Do(func() { b.mu.Lock(); b.diskReserved -= n; b.mu.Unlock() }) }, nil
}

// Reserve a worst-case wire-byte allowance before any network I/O. Actual
// consumed bytes stay charged for this pass; unused capacity is returned.
func (b *passBudget) reserveTransfer(n int64) (func(int64), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n <= 0 || n > maxPassBytes-b.used-b.transferReserved {
		return nil, errBudget
	}
	b.transferReserved += n
	var once sync.Once
	return func(used int64) {
		once.Do(func() { b.mu.Lock(); b.transferReserved -= n; b.used += min(max(used, 0), n); b.mu.Unlock() })
	}, nil
}

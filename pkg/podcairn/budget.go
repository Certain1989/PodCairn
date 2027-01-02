package podcairn

import (
	"errors"
	"math"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// maxEpisodeBytes is the supported format ceiling for one episode media
	// object: every layer that qualifies, stores, verifies, serves, repairs
	// or restores archived media accepts objects up to this size. It keeps
	// 32-bit container offsets valid. The deployment's acquisition limit
	// (ACQUISITION_MAX_EPISODE_MIB) selects what new work may fetch, with
	// defaultEpisodeBytes as its conservative default; lowering it never
	// invalidates retained originals.
	maxEpisodeBytes     int64 = 4 << 30
	defaultEpisodeBytes int64 = 2 << 30
	// The derivative that PodCairn makes, and the publisher's image it is
	// made from.
	maxCoverBytes        int64 = 5 << 20
	maxArtworkInputBytes int64 = 64 << 20
	maxPassBytes         int64 = 4 << 30
	// At most two repair previews hold durable reservations at once; each
	// may need one complete supported episode.
	maxRepairReservationBytes = 2 * maxEpisodeBytes
	maxPassAttempts           = 100
)

var errBudget = errors.New("acquisition resource budget exhausted")

// A real capacity decision is distinct from ledger contention or an invalid
// request. Keep the existing public error classification and pass only bounded,
// nonsecret evidence to the owning archive after the ledger has unlocked.
type diskReservationDenied struct {
	device   uint64
	deferral diskDeferral
}

func (e *diskReservationDenied) Error() string { return errBudget.Error() }
func (e *diskReservationDenied) Unwrap() error { return errBudget }

// A deployment can increase the absolute reserve and select a percentage,
// including zero, but cannot eliminate the independent conservative floor.
// This policy is resolved before CLI or service admission. Source settings
// in a portable backup do not automatically select a destination reserve.
type diskReservePolicy struct {
	absolute, percent int64
	rest              int64 // what even essential work leaves free; 0 is the default
}

func defaultDiskReserve() diskReservePolicy {
	return diskReservePolicy{absolute: defaultEpisodeBytes, percent: 5}
}

func (p diskReservePolicy) effective() diskReservePolicy {
	if p.absolute == 0 {
		return defaultDiskReserve()
	}
	return p
}

func (p diskReservePolicy) floor(total int64) int64 {
	p = p.effective()
	// Split the product to avoid overflowing the signed byte count.
	return max(p.absolute, total/100*p.percent+(total%100)*p.percent/100)
}

func (p diskReservePolicy) essential(total int64) int64 {
	if p.rest != 0 {
		return p.rest
	}
	return min(essentialDiskRest, p.floor(total))
}

type diskDeferral struct {
	Bytes    int64     `json:"requested_bytes"`
	Reason   string    `json:"reason"`
	Observed time.Time `json:"observed_at"`
}

// Accumulated archive sizes are limited by the actual filesystem and the
// representable signed byte count, not a fixed archive capacity ceiling.
func checkedArchiveBytes(parts ...int64) (int64, error) {
	var total int64
	for _, n := range parts {
		if n < 0 || n > math.MaxInt64-total {
			return 0, errBudget
		}
		total += n
	}
	return total, nil
}

type diskSpace func() (available, capacity int64, err error)

type passBudget struct {
	mu                     sync.Mutex
	used, transferReserved int64
	attempts               int
	limits                 resourceBudgets
}

func newPassBudget() *passBudget {
	return newAcquisitionPassBudget(defaultResourceBudgets())
}

// A repair fetches one archived episode of any supported size. The pass limit
// of new downloads doesn't apply: it is smaller than the largest episode with
// the byte that detects a longer one.
func newRepairBudget() *passBudget {
	limits := defaultResourceBudgets()
	limits.PassMiB = int(2 * maxEpisodeBytes >> 20)
	return newAcquisitionPassBudget(limits)
}

func newAcquisitionPassBudget(limits resourceBudgets) *passBudget {
	return &passBudget{limits: limits.effective()}
}

// All allocations on one underlying device share a ledger, even through
// distinct bind mounts, subvolumes or datasets, see diskPool. Independent devices do not compete. Actual free
// space includes previous orphan/temp files; no eviction or cleanup by guess.
type diskLedger struct {
	sync.Mutex
	reserved map[diskPool]int64
	needed   map[diskPool]int64 // the part of it for essential work
	policy   diskReservePolicy
	deferred map[uint64]diskDeferral
}

var sharedDisk diskLedger

func availableDisk(d *os.File) (int64, int64, error) {
	var fs unix.Statfs_t
	if unix.Fstatfs(int(d.Fd()), &fs) != nil || fs.Bsize <= 0 || fs.Blocks > math.MaxInt64/uint64(fs.Bsize) || fs.Bavail > fs.Blocks {
		return 0, 0, errBudget
	}
	return int64(fs.Bavail) * fs.Bsize, int64(fs.Blocks) * fs.Bsize, nil
}

func (p diskReservePolicy) fits(avail, total, reserved, n int64) bool {
	floor := p.floor(total)
	return n > 0 && reserved >= 0 && total >= avail && avail >= floor && reserved <= avail-floor && n <= avail-floor-reserved
}

func (l *diskLedger) setDeploymentPolicy(p diskReservePolicy) error {
	l.Lock()
	defer l.Unlock()
	if len(l.reserved) != 0 {
		if l.policy.effective() == p.effective() {
			return nil
		}
		return errBudget
	}
	l.policy = p
	l.deferred = nil
	return nil
}

// waitLock waits for others to finish their short look at the ledger. Two
// reservations at the same moment do not mean that space is missing. It gives
// up when storage does not answer another one.
func (l *diskLedger) waitLock() bool {
	for deadline := time.Now().Add(2 * time.Second); !l.TryLock(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			return false
		}
	}
	return true
}

func reserveSharedDisk(d *os.File, n int64) (func(), error) {
	return reserveDisk(d, n, false)
}

// essentialDiskRest stays free even for work that may use the reserve.
const essentialDiskRest int64 = 64 << 20

// reserveEssentialDisk is for what keeps the archive usable when space runs
// out: saving what happened, starting, deleting and sending feeds. That is what
// the reserve is kept for. It ignores the space promised to downloads, which
// they count again while they write, but not what other such work was promised.
func reserveEssentialDisk(d *os.File, n int64) (func(), error) {
	return reserveDisk(d, n, true)
}

func reserveDisk(d *os.File, n int64, essential bool) (func(), error) {
	var st unix.Stat_t
	if unix.Fstat(int(d.Fd()), &st) != nil {
		return nil, errBudget
	}
	if notePool(d, uint64(st.Dev)) != nil {
		return nil, errBudget
	}
	return sharedDisk.reserveDeviceFor(uint64(st.Dev), func() (int64, int64, error) { return availableDisk(d) }, n, essential)
}

func (l *diskLedger) reserveDevice(device uint64, space diskSpace, n int64) (func(), error) {
	return l.reserveDeviceFor(device, space, n, false)
}

func (l *diskLedger) reserveDeviceFor(device uint64, space diskSpace, n int64, essential bool) (func(), error) {
	if !l.waitLock() {
		return nil, errBudget
	}
	defer l.Unlock()
	pool := poolOf(device)
	avail, total, err := space()
	if n <= 0 {
		return nil, errBudget
	}
	fits := l.policy.fits(avail, total, pool.promised(l.reserved), n)
	if essential {
		fits = total >= avail && n <= avail-l.policy.essential(total)-pool.promised(l.needed)
	}
	if err != nil || !fits {
		reason := "insufficient-headroom"
		if err != nil || avail < 0 || total < avail {
			reason = "capacity-unknown"
		}
		if l.deferred == nil {
			l.deferred = make(map[uint64]diskDeferral)
		}
		observed := diskDeferral{n, reason, time.Now().UTC()}
		// A later smaller denial is not proof the earlier requirement fits.
		if last, ok := l.deferred[device]; ok && last.Reason == "insufficient-headroom" && reason == last.Reason {
			observed.Bytes = max(observed.Bytes, last.Bytes)
		}
		l.deferred[device] = observed
		return nil, &diskReservationDenied{device: device, deferral: diskDeferral{n, reason, observed.Observed}}
	}
	if last, ok := l.deferred[device]; ok && n >= last.Bytes {
		delete(l.deferred, device)
	}
	if l.reserved == nil {
		l.reserved = make(map[diskPool]int64)
	}
	if l.needed == nil {
		l.needed = make(map[diskPool]int64)
	}
	l.reserved[pool] += n
	var needed int64
	if essential {
		needed = n
	}
	l.needed[pool] += needed
	var once sync.Once
	return func() {
		once.Do(func() {
			l.Lock()
			l.reserved[pool] -= n
			l.needed[pool] -= needed
			if l.reserved[pool] == 0 {
				delete(l.reserved, pool)
				delete(l.needed, pool)
			}
			l.Unlock()
		})
	}, nil
}

func (b *passBudget) attempt() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.attempts >= b.limits.effective().PassAttempts {
		return false
	}
	b.attempts++
	return true
}

// Reserve a worst-case wire-byte allowance before any network I/O. Actual
// consumed bytes stay charged for this pass; unused capacity is returned.
func (b *passBudget) reserveTransfer(n int64) (func(int64), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n <= 0 || n > b.limits.effective().passBytes()-b.used-b.transferReserved {
		return nil, errBudget
	}
	b.transferReserved += n
	var once sync.Once
	return func(used int64) {
		once.Do(func() { b.mu.Lock(); b.transferReserved -= n; b.used += min(max(used, 0), n); b.mu.Unlock() })
	}, nil
}

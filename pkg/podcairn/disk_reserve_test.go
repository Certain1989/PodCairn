package podcairn

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDeploymentDiskReservePolicy(t *testing.T) {
	const gib = int64(1 << 30)
	for _, tc := range []struct{ absolute, percent string }{{"", "5"}, {"2147483647", "0"}, {"-1", "5"}, {"9223372036854775808", "5"}, {"2147483648", ""}, {"2147483648", "-1"}, {"2147483648", "100"}, {"2147483648", "1.5"}} {
		if _, e := testDiskReserve(tc.absolute, tc.percent); e == nil {
			t.Fatal("accepted invalid reserve", tc)
		}
	}
	p, e := testDiskReserve("2147483648", "0")
	catMust(t, e)
	if p.floor(100*gib) != 2*gib || p.fits(2*gib, 100*gib, 0, 1) || !p.fits(2*gib+1, 100*gib, 0, 1) {
		t.Fatal("absolute floor not independently enforced")
	}
	p, e = testDiskReserve("4294967296", "10")
	catMust(t, e)
	if p.floor(20*gib) != 4*gib || p.floor(100*gib) != 10*gib || defaultDiskReserve().floor(100*gib) != 5*gib {
		t.Fatal("incorrect effective reserve")
	}
	p, e = testDiskReserve("2147483648", "99")
	catMust(t, e)
	if got := p.floor(math.MaxInt64); got <= math.MaxInt64/2 || got >= math.MaxInt64 {
		t.Fatal("percentage arithmetic overflow", got)
	}
}

func TestDiskReserveDeferralAndRecovery(t *testing.T) {
	const gib = int64(1 << 30)
	p, e := testDiskReserve("4294967296", "10")
	catMust(t, e)
	l := diskLedger{policy: p}
	space := func() (int64, int64, error) { return 12 * gib, 100 * gib, nil }
	first, e := l.reserveDevice(1, space, gib)
	catMust(t, e)
	defer first()
	if release, e := l.reserveDevice(1, space, 2*gib); !errors.Is(e, errBudget) || release != nil {
		t.Fatal("shared-device reservation crossed reserve")
	}
	other, e := l.reserveDevice(2, space, 2*gib)
	catMust(t, e)
	defer other()
	v := l.storageSnapshot(1, space, "media")
	if !v.Known || v.Floor != 10*gib || v.Reserved != gib || v.Headroom != gib || v.Deferral == nil || v.Deferral.Reason != "insufficient-headroom" || v.Deferral.Bytes != 2*gib || v.Deferral.Observed.IsZero() {
		t.Fatal("incorrect deferral evidence", v)
	}
	if v := l.storageSnapshot(2, space, "backup"); v.Deferral != nil || v.Reserved != 2*gib {
		t.Fatal("deferral leaked to distinct device", v)
	}
	unknown := func() (int64, int64, error) { return 0, 0, errors.New("synthetic statfs failure") }
	if release, e := l.reserveDevice(2, unknown, 1); !errors.Is(e, errBudget) || release != nil {
		t.Fatal("admitted unknown capacity")
	}
	if v := l.storageSnapshot(2, unknown, "backup"); v.Known || v.Deferral == nil || v.Deferral.Reason != "capacity-unknown" {
		t.Fatal("unknown capacity presented as known", v)
	}
	full := func() (int64, int64, error) { return 0, 100 * gib, nil }
	if release, e := l.reserveDevice(3, full, 1); !errors.Is(e, errBudget) || release != nil {
		t.Fatal("admitted full device")
	}
	if e := l.setDeploymentPolicy(defaultDiskReserve()); e == nil {
		t.Fatal("changed policy during live reservations")
	}
	first()
	first() // release is idempotent
	recovered, e := l.reserveDevice(1, space, 2*gib)
	catMust(t, e)
	recovered()
	if v := l.storageSnapshot(1, space, "media"); v.Deferral != nil || v.Reserved != 0 || v.Headroom != 2*gib {
		t.Fatal("did not recover after space returned", v)
	}
}

func TestDeploymentDiskReserveActualAdmission(t *testing.T) {
	// No actual disk fill: set a reserve larger than every representable
	// filesystem measurement, then exercise the real descriptor path.
	t.Setenv("DISK_RESERVE_BYTES", "9223372036854775807")
	t.Setenv("DISK_RESERVE_PERCENT", "0")
	defer func() { catMust(t, sharedDisk.setDeploymentPolicy(defaultDiskReserve())) }()
	cfg := LoadConfig()
	_, effective, e := resolveLocalPreferences(nil, cfg.preferenceOverrides)
	catMust(t, e)
	catMust(t, sharedDisk.setDeploymentPolicy(effective.reserve))
	d, e := os.Open(t.TempDir())
	catMust(t, e)
	defer d.Close()
	if release, e := reserveSharedDisk(d, 1); !errors.Is(e, errBudget) || release != nil {
		t.Fatal("actual admission ignored deployment policy")
	}
	dev, ok := rootDevice(d)
	if !ok {
		t.Fatal("no actual device")
	}
	v := sharedDisk.storageSnapshot(dev, func() (int64, int64, error) { return availableDisk(d) }, "synthetic")
	if !v.Known || v.Floor != math.MaxInt64 || v.Deferral == nil || v.Reserved != 0 {
		t.Fatal("status diverged from actual admission", v)
	}
}

func testDiskReserve(absolute, percent string) (diskReservePolicy, error) {
	_, p, e := resolveLocalPreferences(preferenceValues{"DISK_RESERVE_BYTES": absolute, "DISK_RESERVE_PERCENT": percent}, nil)
	return p.reserve, e
}

// Reservations at the same moment wait for each other instead of being taken
// for a lack of space.
func TestDiskReservationsAtTheSameTime(t *testing.T) {
	var l diskLedger
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 20 {
				release, e := l.reserveDevice(1, func() (int64, int64, error) {
					time.Sleep(100 * time.Microsecond)
					return 100 << 30, 200 << 30, nil
				}, 1)
				if e != nil {
					t.Error("refused with enough space", e)
					return
				}
				release()
			}
		})
	}
	wg.Wait()
	if len(l.reserved) != 0 {
		t.Fatal("space still reserved", l.reserved)
	}
}

// Two pieces of essential work don't count on the same free space. Downloads
// don't take it from them.
func TestEssentialWorkSharesTheReserve(t *testing.T) {
	const total = 100 << 30
	l := diskLedger{policy: diskReservePolicy{}}
	rest := l.policy.essential(total)
	space := func() (int64, int64, error) { return rest + 10<<20, total, nil }
	reserve := func(n int64) func() {
		release, e := l.reserveDeviceFor(1, space, n, true)
		if e != nil {
			return nil
		}
		return release
	}
	l.reserved = map[diskPool]int64{{device: 1}: 1 << 30} // a download
	first := reserve(8 << 20)
	if first == nil {
		t.Fatal("refused because of a download")
	}
	if reserve(8<<20) != nil {
		t.Fatal("promised twice")
	}
	if small := reserve(2 << 20); small == nil {
		t.Fatal("still fits")
	} else {
		small()
	}
	first()
	if again := reserve(8 << 20); again == nil {
		t.Fatal("not given back")
	} else {
		again()
	}
	if l.needed[diskPool{device: 1}] != 0 {
		t.Fatal("left", l.needed)
	}
}

// Saving a large feed asks for the space that it takes, not for the usual
// small amount.
func TestLargeFeedAsksForItsSpace(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	item := func(n int, notes string) string {
		return fmt.Sprintf(`<item><title>Episode</title><guid>g%d</guid><description>%s</description><enclosure url="https://media.invalid/%d.mp3" type="audio/mpeg"/></item>`, n, notes, n)
	}
	size := func() int64 {
		st, e := r.catalogue.file.Stat()
		catMust(t, e)
		return st.Size()
	}
	var texts, many strings.Builder
	for i := range 60 {
		texts.WriteString(item(i, strings.Repeat("synthetic words ", 40000)))
	}
	for i := range 4000 {
		many.WriteString(item(i, ""))
	}
	feeds := map[string]string{"/texts": texts.String(), "/many": many.String()}
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, []byte("<rss><channel><title>Show</title>"+feeds[req.URL.Path]+"</channel></rss>"), "application/rss+xml"), nil
	})
	for path, items := range feeds {
		feed, e := parseWholeFeed([]byte("<rss><channel>"+items+"</channel></rss>"), nil, "https://media.invalid"+path, defaultResourceBudgets())
		catMust(t, e)
		var asked int64
		stop := errors.New("stop")
		address := "https://media.invalid" + path
		if e = commitCatalogueFeed(ctx, r.catalogue, strings.Repeat("a", 32), feedScope{requested: address, effective: address}, feed, func(*sql.Tx) error {
			sharedDisk.Lock()
			defer sharedDisk.Unlock()
			for _, n := range sharedDisk.needed {
				asked += n
			}
			return stop
		}); !errors.Is(e, stop) || asked < feed.growth() {
			t.Fatal("saved without asking for the space", path, asked, feed.growth(), e)
		}
		before := size()
		_, e = createCatalogueSubscription(ctx, r, client, address)
		catMust(t, e)
		if grown := size() - before; grown > feed.growth() || grown < feed.growth()/8 {
			t.Errorf("%s: grew by %d, expected at most %d", path, grown, feed.growth())
		}
	}
}

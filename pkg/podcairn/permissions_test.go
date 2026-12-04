package podcairn

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// Linux POSIX ACL xattr format: v2 header followed by tag, permissions and
// identifier. A named user masked to zero leaves the mode at 0600/0700.
func maskedPrivateACL(ownerPerm uint16) []byte {
	const undefined = ^uint32(0)
	entries := []struct {
		tag, perm uint16
		id        uint32
	}{{1, ownerPerm, undefined}, {2, 4, uint32(os.Geteuid()) + 1}, {4, 0, undefined}, {16, 0, undefined}, {32, 0, undefined}}
	b := make([]byte, 4+8*len(entries))
	binary.LittleEndian.PutUint32(b, 2)
	for i, v := range entries {
		p := b[4+i*8:]
		binary.LittleEndian.PutUint16(p, v.tag)
		binary.LittleEndian.PutUint16(p[2:], v.perm)
		binary.LittleEndian.PutUint32(p[4:], v.id)
	}
	return b
}

func TestPrivatePermissionAdmission(t *testing.T) {
	d, e := openAbsoluteDir(privateTestDir(t, filepath.Join(t.TempDir(), "private")))
	catMust(t, e)
	defer d.Close()
	if !ownedPrivateDir(d) {
		t.Fatal("valid private directory rejected")
	}
	f, e := openRegularAt(d, "object", unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, privateFileMode)
	catMust(t, e)
	defer f.Close()
	if !privateRegular(f) {
		t.Fatal("valid private file rejected")
	}
	for _, tc := range []struct {
		f       *os.File
		mode    uint32
		valid   func(*os.File) bool
		correct uint32
	}{{f, 0640, privateRegular, privateFileMode}, {f, 04600, privateRegular, privateFileMode}, {d, 0750, ownedPrivateDir, privateDirMode}, {d, 02700, ownedPrivateDir, privateDirMode}} {
		catMust(t, unix.Fchmod(int(tc.f.Fd()), tc.mode))
		if tc.valid(tc.f) {
			t.Fatal("unsafe mode accepted", tc.mode)
		}
		catMust(t, unix.Fchmod(int(tc.f.Fd()), tc.correct))
		if !tc.valid(tc.f) {
			t.Fatal("restored mode refused")
		}
	}
	// With a secondary group, exercise a real ownership mismatch while
	// retaining otherwise valid private mode bits.
	groups, e := os.Getgroups()
	catMust(t, e)
	for _, group := range groups {
		if group == os.Getegid() {
			continue
		}
		catMust(t, unix.Fchown(int(f.Fd()), -1, group))
		if privateRegular(f) {
			t.Fatal("foreign private file group accepted")
		}
		catMust(t, unix.Fchown(int(f.Fd()), -1, os.Getegid()))
		if !privateRegular(f) {
			t.Fatal("correct private group refused")
		}
		t.Log("actual secondary-group mismatch rejected")
		break
	}
	catMust(t, unix.Fsetxattr(int(f.Fd()), "system.posix_acl_access", maskedPrivateACL(6), 0))
	st, e := f.Stat()
	catMust(t, e)
	if st.Mode().Perm() != privateFileMode || privateRegular(f) {
		t.Fatal("masked extended ACL accepted")
	}
	catMust(t, unix.Fremovexattr(int(f.Fd()), "system.posix_acl_access"))
	if !privateRegular(f) {
		t.Fatal("private file not readmitted after explicit correction")
	}
	catMust(t, unix.Fsetxattr(int(d.Fd()), "system.posix_acl_default", maskedPrivateACL(7), 0))
	if ownedPrivateDir(d) {
		t.Fatal("inheritable ACL accepted")
	}
	if child, e := mkdirOwned(d, "child"); e == nil {
		child.Close()
		t.Fatal("created directory with inherited ACL accepted")
	}
	if child, e := openRegularAt(d, "inherited", unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, privateFileMode); e == nil {
		child.Close()
		t.Fatal("created file with inherited ACL accepted")
	}
	catMust(t, unix.Fremovexattr(int(d.Fd()), "system.posix_acl_default"))
	if !ownedPrivateDir(d) {
		t.Fatal("private directory not readmitted after explicit correction")
	}
}

func TestPrivatePermissionArchiveAdmission(t *testing.T) {
	ctx := context.Background()
	cfg := emptyStartupConfig(t)
	r, _, e := openStartupArchive(ctx, cfg, false, true)
	catMust(t, e)
	id := r.id
	seedCatalogue(t, r.catalogue)
	catMust(t, r.Close())
	path := filepath.Join(cfg.ConfigDir, catalogueName)
	f, e := os.Open(path)
	catMust(t, e)
	catMust(t, unix.Fsetxattr(int(f.Fd()), "system.posix_acl_access", maskedPrivateACL(6), 0))
	catMust(t, f.Close())
	if r, _, e = openStartupArchive(ctx, cfg, false, true); e == nil {
		r.Close()
		t.Fatal("archive with extended catalogue ACL admitted")
	}
	f, e = os.Open(path)
	catMust(t, e)
	catMust(t, unix.Fremovexattr(int(f.Fd()), "system.posix_acl_access"))
	catMust(t, f.Close())
	r, _, e = openStartupArchive(ctx, cfg, false, false)
	catMust(t, e)
	defer r.Close()
	if r.id != id {
		t.Fatal("archive identity changed")
	}
	catalogueCount(t, r.catalogue, "episodes", 1)
}

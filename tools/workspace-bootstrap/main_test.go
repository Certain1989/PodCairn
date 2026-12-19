// SPDX-License-Identifier: MIT
package main

import (
	"archive/tar"
	"os"
	"path/filepath"
	"testing"
)

func archive(t *testing.T, root, name string, entries []tar.Header) {
	t.Helper()
	f, err := os.Create(filepath.Join(root, name+".tar"))
	if err != nil {
		t.Fatal(err)
	}
	w := tar.NewWriter(f)
	for _, h := range entries {
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := w.Write([]byte("synthetic")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func baseArchives(t *testing.T) (string, string) {
	t.Helper()
	root, target := t.TempDir(), t.TempDir()
	for _, name := range roots {
		archive(t, root, name, nil)
	}
	for _, name := range roots {
		if err := os.Mkdir(filepath.Join(target, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return root, target
}

func TestCopyRootPreservesFilesOwnershipModesAndLinks(t *testing.T) {
	root, target := baseArchives(t)
	archive(t, root, "usr", []tar.Header{
		{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755, Uid: os.Getuid(), Gid: os.Getgid()},
		{Name: "./bin/", Typeflag: tar.TypeDir, Mode: 0o755, Uid: os.Getuid(), Gid: os.Getgid()},
		{Name: "./bin/tool", Typeflag: tar.TypeReg, Mode: 0o4755, Uid: os.Getuid(), Gid: os.Getgid(), Size: 9},
		{Name: "tool", Typeflag: tar.TypeSymlink, Mode: 0o777, Uid: os.Getuid(), Gid: os.Getgid(), Linkname: "bin/tool"},
	})
	archive(t, root, "etc", []tar.Header{
		{Name: "hosts", Typeflag: tar.TypeReg, Mode: 0o644, Uid: os.Getuid(), Gid: os.Getgid(), Size: 9},
	})
	if err := copyRoot(root, target); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(target, "usr", "bin", "tool"))
	if err != nil || string(got) != "synthetic" {
		t.Fatalf("copied content = %q, err=%v", got, err)
	}
	info, err := os.Stat(filepath.Join(target, "usr", "bin", "tool"))
	if err != nil || info.Mode().Perm() != 0o755 || info.Mode()&os.ModeSetuid == 0 {
		t.Fatalf("copied mode = %v, err=%v", info.Mode(), err)
	}
	link, err := os.Readlink(filepath.Join(target, "usr", "tool"))
	if err != nil || link != "bin/tool" {
		t.Fatalf("copied link = %q, err=%v", link, err)
	}
	if _, err := os.Lstat(filepath.Join(target, "etc", "hosts")); !os.IsNotExist(err) {
		t.Fatalf("runtime-managed hosts mount was copied: %v", err)
	}
}

func TestCopyRootRejectsEscapingLinks(t *testing.T) {
	for _, link := range []string{"../../../outside", "../../../../outside"} {
		t.Run(link, func(t *testing.T) {
			root, target := baseArchives(t)
			archive(t, root, "usr", []tar.Header{{Name: "bad", Typeflag: tar.TypeSymlink, Mode: 0o777, Linkname: link}})
			if err := copyRoot(root, target); err == nil {
				t.Fatal("unsafe link accepted")
			}
			if _, err := os.Lstat(filepath.Join(target, "usr", "bad")); !os.IsNotExist(err) {
				t.Fatalf("unsafe output remains: %v", err)
			}
		})
	}
}

func TestCopyRootAllowsCrossRootRelativeLink(t *testing.T) {
	root, target := baseArchives(t)
	archive(t, root, "usr", []tar.Header{
		{Name: "bin", Typeflag: tar.TypeDir, Mode: 0o755, Uid: os.Getuid(), Gid: os.Getgid()},
		{Name: "bin/tool", Typeflag: tar.TypeSymlink, Mode: 0o777, Uid: os.Getuid(), Gid: os.Getgid(), Linkname: "../../bin/tool"},
	})
	if err := copyRoot(root, target); err != nil {
		t.Fatal(err)
	}
	link, err := os.Readlink(filepath.Join(target, "usr", "bin", "tool"))
	if err != nil || link != "../../bin/tool" {
		t.Fatalf("cross-root link = %q, err=%v", link, err)
	}
}

func TestCopyRootAllowsPinnedAbsoluteContainerLink(t *testing.T) {
	root, target := baseArchives(t)
	archive(t, root, "etc", []tar.Header{{Name: "mtab", Typeflag: tar.TypeSymlink, Mode: 0o777,
		Uid: os.Getuid(), Gid: os.Getgid(), Linkname: "/proc/mounts"}})
	if err := copyRoot(root, target); err != nil {
		t.Fatal(err)
	}
	link, err := os.Readlink(filepath.Join(target, "etc", "mtab"))
	if err != nil || link != "/proc/mounts" {
		t.Fatalf("absolute container link = %q, err=%v", link, err)
	}
}

func TestCopyRootAllowsNormalizedAbsoluteContainerLink(t *testing.T) {
	root, target := baseArchives(t)
	archive(t, root, "usr", []tar.Header{
		{Name: "lib", Typeflag: tar.TypeDir, Mode: 0o755, Uid: os.Getuid(), Gid: os.Getgid()},
		{Name: "lib/tool", Typeflag: tar.TypeSymlink, Mode: 0o777, Uid: os.Getuid(), Gid: os.Getgid(), Linkname: "/usr/lib/../bin/tool"},
	})
	if err := copyRoot(root, target); err != nil {
		t.Fatal(err)
	}
	link, err := os.Readlink(filepath.Join(target, "usr", "lib", "tool"))
	if err != nil || link != "/usr/lib/../bin/tool" {
		t.Fatalf("absolute container link = %q, err=%v", link, err)
	}
}

func TestCopyRootRejectsTraversalAndSpecialEntries(t *testing.T) {
	for _, h := range []tar.Header{
		{Name: "../outside", Typeflag: tar.TypeReg, Mode: 0o644, Size: 9},
		{Name: "fifo", Typeflag: tar.TypeFifo, Mode: 0o600},
	} {
		root, target := baseArchives(t)
		archive(t, root, "usr", []tar.Header{h})
		if err := copyRoot(root, target); err == nil {
			t.Fatalf("unsafe entry accepted: %+v", h)
		}
	}
	root, target := baseArchives(t)
	archive(t, root, "usr", []tar.Header{
		{Name: "alias", Typeflag: tar.TypeSymlink, Mode: 0o777, Linkname: "/tmp"},
		{Name: "alias/marker", Typeflag: tar.TypeReg, Mode: 0o644, Size: 9},
	})
	if err := copyRoot(root, target); err == nil {
		t.Fatal("archive child through symlink accepted")
	}
}

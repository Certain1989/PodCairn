// SPDX-License-Identifier: MIT
package main

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

var roots = []string{"usr", "etc", "var", "root", "run", "opt", "home", "boot"}

const maxRootBytes = 2048 * 1024 * 1024

func copyRoot(source, destination string) error {
	root, err := filepath.Abs(source)
	if err != nil {
		return err
	}
	var dirs []directoryMode
	var links []hardLink
	seen := make(map[string]bool)
	for _, rootName := range roots {
		if err := os.MkdirAll(filepath.Join(destination, rootName), 0o755); err != nil {
			return errors.New("cannot prepare bounded package filesystem")
		}
		file, err := os.Open(filepath.Join(root, rootName+".tar"))
		if err != nil {
			return errors.New("cannot open pinned base archive")
		}
		reader := tar.NewReader(file)
		archiveSeen := make(map[string]byte)
		var entries, bytes int64
		rootSeen := false
		for {
			header, err := reader.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				file.Close()
				return errors.New("invalid pinned base archive")
			}
			memberName := header.Name
			if strings.HasPrefix(memberName, "./") {
				memberName = strings.TrimPrefix(memberName, "./")
			}
			// Go's tar reader retains the conventional trailing slash on
			// directory records; Python's validation parser removes it.
			if header.Typeflag == tar.TypeDir {
				memberName = strings.TrimSuffix(memberName, "/")
			}
			if memberName == "" || memberName == "." {
				if rootSeen || header.Typeflag != tar.TypeDir || header.Size != 0 || header.Uid < 0 || header.Gid < 0 || header.Mode < 0 || header.Mode > 0o7777 {
					file.Close()
					return errors.New("invalid pinned base archive root")
				}
				rootSeen = true
				continue
			}
			rel := filepath.Clean(filepath.FromSlash(memberName))
			entries++
			bytes += header.Size
			if filepath.IsAbs(rel) || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.ToSlash(rel) != memberName || seen[rootName+"/"+rel] {
				file.Close()
				return errors.New("unsafe pinned base archive path")
			}
			if entries > 250000 || bytes > maxRootBytes {
				file.Close()
				return errors.New("pinned base archive exceeds limit")
			}
			seen[rootName+"/"+rel] = true
			if rootName == "etc" && (rel == "hosts" || rel == "hostname" || rel == "resolv.conf") {
				continue
			}
			for parent := filepath.Dir(rel); parent != "."; parent = filepath.Dir(parent) {
				if kind, exists := archiveSeen[parent]; exists && kind != tar.TypeDir {
					file.Close()
					return errors.New("pinned base archive has a non-directory parent")
				}
			}
			target := filepath.Join(destination, rootName, rel)
			if header.Uid < 0 || header.Gid < 0 || header.Size < 0 || header.Size > 1<<30 || header.Mode < 0 || header.Mode > 0o7777 {
				file.Close()
				return errors.New("invalid pinned base metadata")
			}
			switch header.Typeflag {
			case tar.TypeDir:
				if err := os.MkdirAll(target, 0o700); err != nil {
					file.Close()
					return errors.New("cannot create bounded package directory")
				}
				dirs = append(dirs, directoryMode{target, header.Mode, header.Uid, header.Gid})
				archiveSeen[rel] = tar.TypeDir
			case tar.TypeReg, tar.TypeRegA:
				if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
					file.Close()
					return errors.New("cannot prepare bounded package directory")
				}
				out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
				if err != nil {
					file.Close()
					return errors.New("cannot write bounded package file")
				}
				_, copyErr := io.CopyN(out, reader, header.Size)
				if copyErr == nil {
					copyErr = out.Chown(header.Uid, header.Gid)
				}
				if copyErr == nil {
					copyErr = out.Chmod(nativeMode(header.Mode))
				}
				closeErr := out.Close()
				if copyErr != nil || closeErr != nil {
					file.Close()
					return errors.New("incomplete pinned base file")
				}
				archiveSeen[rel] = tar.TypeReg
			case tar.TypeSymlink:
				link := header.Linkname
				// These archives are separate directory exports of one root.
				// Resolve relative links against that combined root so links
				// from /usr into /bin remain in-bounds.
				resolved := filepath.Clean(filepath.Join(rootName, filepath.Dir(rel), link))
				// An absolute symlink is rooted at the container filesystem.
				// filepath.Clean models Linux's root-clamped /.. resolution.
				absoluteSafe := filepath.IsAbs(link) && !strings.Contains(link, "\\") && filepath.IsAbs(filepath.Clean(link))
				relativeSafe := !filepath.IsAbs(link) && resolved != ".." && !strings.HasPrefix(resolved, ".."+string(filepath.Separator))
				if !absoluteSafe && !relativeSafe {
					file.Close()
					return errors.New("unsafe pinned base link")
				}
				if err := os.Symlink(link, target); err != nil {
					file.Close()
					return errors.New("cannot create pinned base link")
				}
				if err := os.Lchown(target, header.Uid, header.Gid); err != nil {
					file.Close()
					return errors.New("cannot preserve pinned base link owner")
				}
				archiveSeen[rel] = tar.TypeSymlink
			case tar.TypeLink:
				link := filepath.Clean(filepath.FromSlash(header.Linkname))
				if filepath.IsAbs(link) || link == "." || link == ".." || strings.HasPrefix(link, ".."+string(filepath.Separator)) || archiveSeen[link] != tar.TypeReg {
					file.Close()
					return errors.New("unsafe pinned base hardlink")
				}
				links = append(links, hardLink{filepath.Join(destination, rootName, link), target})
				archiveSeen[rel] = tar.TypeReg
			default:
				file.Close()
				return errors.New("unsupported pinned base archive entry")
			}
		}
		if err := file.Close(); err != nil {
			return errors.New("cannot close pinned base archive")
		}
	}
	for _, link := range links {
		if err := os.Link(link.source, link.target); err != nil {
			return errors.New("cannot restore pinned base hardlink")
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i].path) > len(dirs[j].path) })
	for _, dir := range dirs {
		if err := os.Chown(dir.path, dir.uid, dir.gid); err != nil {
			return errors.New("cannot preserve pinned base directory owner")
		}
		if err := os.Chmod(dir.path, nativeMode(dir.mode)); err != nil {
			return errors.New("cannot preserve pinned base directory mode")
		}
	}
	tmp := filepath.Join(destination, "tmp")
	if err := os.MkdirAll(tmp, 0o1777); err != nil {
		return errors.New("cannot prepare bounded temporary filesystem")
	}
	marker := filepath.Join(tmp, ".podcairn-base-ready")
	if err := os.WriteFile(marker, []byte("ready\n"), 0o444); err != nil {
		return errors.New("cannot publish bounded workspace readiness")
	}
	return nil
}

type directoryMode struct {
	path     string
	mode     int64
	uid, gid int
}
type hardLink struct{ source, target string }

func nativeMode(mode int64) os.FileMode {
	result := os.FileMode(mode & 0o777)
	if mode&0o4000 != 0 {
		result |= os.ModeSetuid
	}
	if mode&0o2000 != 0 {
		result |= os.ModeSetgid
	}
	if mode&0o1000 != 0 {
		result |= os.ModeSticky
	}
	return result
}

func main() {
	if len(os.Args) != 2 || os.Args[1] != "install" {
		fmt.Fprintln(os.Stderr, "invalid workspace bootstrap invocation")
		os.Exit(2)
	}
	if err := copyRoot("/input/base", "/"); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
	fmt.Fprintln(os.Stdout, "workspace-bootstrap-ready")
	// Start the single bounded package transaction as the container's initial
	// process. This keeps command creation inside the same ordinary container
	// lifecycle as the authenticated bootstrap, without a second daemon exec
	// operation. The script is a fixed read-only input generated and mounted by
	// the trusted host harness; package identities are validated before here.
	if err := syscall.Exec("/bin/sh", []string{"sh", "-e", "/input/control/installer.sh"}, []string{
		"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C", "HOME=/root",
		"DEBIAN_FRONTEND=noninteractive", "APT_CONFIG=/input/control/apt.conf",
	}); err != nil {
		category := "unclassified"
		switch {
		case errors.Is(err, syscall.EACCES):
			category = "permission-denied"
		case errors.Is(err, syscall.ENOENT):
			category = "not-found"
		case errors.Is(err, syscall.ENOEXEC):
			category = "invalid-executable"
		case errors.Is(err, syscall.ENOMEM):
			category = "resource-exhausted"
		}
		fmt.Fprintf(os.Stderr, "cannot start bounded package transaction (%s)\n", category)
		os.Exit(1)
	}
}

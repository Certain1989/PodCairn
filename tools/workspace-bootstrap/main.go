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

func copyRoot(source, destination string) error {
	root, err := filepath.Abs(source)
	if err != nil {
		return err
	}
	var dirs []directoryMode
	var links []hardLink
	seen := make(map[string]bool)
	for _, name := range roots {
		if err := os.MkdirAll(filepath.Join(destination, name), 0o755); err != nil {
			return errors.New("cannot prepare bounded package filesystem")
		}
		file, err := os.Open(filepath.Join(root, name+".tar"))
		if err != nil {
			return errors.New("cannot open pinned base archive")
		}
		reader := tar.NewReader(file)
		archiveSeen := make(map[string]byte)
		var entries, bytes int64
		for {
			header, err := reader.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				file.Close()
				return errors.New("invalid pinned base archive")
			}
			rel := filepath.Clean(filepath.FromSlash(header.Name))
			entries++
			bytes += header.Size
			if header.Name == "" || filepath.IsAbs(rel) || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.ToSlash(rel) != header.Name || seen[name+"/"+rel] {
				file.Close()
				return errors.New("unsafe pinned base archive path")
			}
			if entries > 250000 || bytes > 512*1024*1024 {
				file.Close()
				return errors.New("pinned base archive exceeds limit")
			}
			seen[name+"/"+rel] = true
			if name == "etc" && (rel == "hosts" || rel == "hostname" || rel == "resolv.conf") {
				continue
			}
			target := filepath.Join(destination, name, rel)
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
				resolved := filepath.Clean(filepath.Join(filepath.Dir(rel), link))
				absoluteSafe := filepath.IsAbs(link) && !strings.Contains(link, "\\") && !hasParent(link)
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
				links = append(links, hardLink{filepath.Join(destination, name, link), target})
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

func hasParent(path string) bool {
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

func main() {
	if len(os.Args) != 3 || os.Args[1] != "/usr/bin/sleep" || os.Args[2] != "infinity" {
		fmt.Fprintln(os.Stderr, "invalid workspace bootstrap invocation")
		os.Exit(2)
	}
	if err := copyRoot("/input/base", "/"); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
	if err := syscall.Exec("/usr/bin/sleep", []string{"sleep", "infinity"}, os.Environ()); err != nil {
		fmt.Fprintln(os.Stderr, "cannot start bounded workspace")
		os.Exit(1)
	}
}

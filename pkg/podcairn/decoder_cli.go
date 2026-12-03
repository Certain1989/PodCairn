package podcairn

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// The runtime executable is part of the immutable image, not a configurable
// path or a command supplied by an operator, feed, or client. Only tests can
// replace this value (in a _test.go file).
var decoderExecutable = "/podcairn-ffmpeg"
var decoderOwner uint32

const decoderWallLimit = 5 * time.Minute

// One child across acquisition, upstream repair and local requalification.
// This also bounds the aggregate decoder address-space budget independently
// of the configured number of acquisition workers.
var decoderAdmission = make(chan struct{}, 1)

type decoderOutcome string

const (
	decoderQualified     decoderOutcome = "qualified"
	decoderIndeterminate decoderOutcome = "decoder-indeterminate"
	decoderUnavailable   decoderOutcome = "decoder-unavailable"
	decoderBudget        decoderOutcome = "decoder-budget"
	decoderInterrupted   decoderOutcome = "decoder-interrupted"
)

// Decode every audio stream to the null muxer. The patched standalone CLI
// establishes its syscall/descriptor and resource limits before opening the
// input. No output bytes, metadata, or diagnostic text reach PodCairn.
func validateDecoderFile(ctx context.Context, input *intentFile) (decoderOutcome, error) {
	return validateDecoderFileWithin(ctx, input, decoderWallLimit)
}

// The production caller always supplies the fixed wall budget. Keeping the
// duration explicit here permits bounded process-lifecycle regression tests.
func validateDecoderFileWithin(ctx context.Context, input *intentFile, wall time.Duration) (decoderOutcome, error) {
	if ctx.Err() != nil {
		return decoderInterrupted, ctx.Err()
	}
	if input == nil || input.file == nil || input.size <= 0 || input.size > maxEpisodeBytes || input.links != 1 {
		return decoderInterrupted, errInspectionUncertain
	}
	var before, after unix.Stat_t
	fd := int(input.file.Fd())
	flags, err := unix.FcntlInt(input.file.Fd(), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_ACCMODE != unix.O_RDONLY || unix.Fstat(fd, &before) != nil || before.Mode&unix.S_IFMT != unix.S_IFREG || before.Size != input.size || before.Nlink != 1 || before.Uid != uint32(os.Geteuid()) {
		return decoderInterrupted, errInspectionUncertain
	}
	if _, err := input.file.Seek(0, io.SeekStart); err != nil {
		return decoderInterrupted, errInspectionUncertain
	}
	// Runtime file is a root-owned regular executable in the immutable image.
	info, err := os.Lstat(decoderExecutable)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 || info.Mode().Perm()&0111 == 0 {
		return decoderUnavailable, nil
	}
	if owner, ok := info.Sys().(*syscall.Stat_t); !ok || owner.Uid != decoderOwner {
		return decoderUnavailable, nil
	}
	bounded, cancel := context.WithTimeout(ctx, wall)
	defer cancel()
	select {
	case decoderAdmission <- struct{}{}:
		defer func() { <-decoderAdmission }()
	case <-bounded.Done():
		if ctx.Err() != nil {
			return decoderInterrupted, ctx.Err()
		}
		return decoderBudget, nil
	}
	if bounded.Err() != nil {
		if ctx.Err() != nil {
			return decoderInterrupted, ctx.Err()
		}
		return decoderBudget, nil
	}
	// Admission may have taken time. Do not start a child on a descriptor
	// whose identity or metadata changed while waiting for the permit.
	if unix.Fstat(fd, &after) != nil || !statStable(before, after) {
		return decoderInterrupted, errInspectionUncertain
	}
	// No PATH lookup, shell, ambient environment, inherited directory, input
	// pathname, credentials, or output file. ExtraFiles[0] is child fd 3.
	cmd := exec.CommandContext(bounded, decoderExecutable,
		"-nostdin", "-hide_banner", "-v", "error", "-xerror", "-max_error_rate", "0",
		"-abort_on", "empty_output_stream", "-threads", "1", "-filter_threads", "1",
		"-filter_complex_threads", "1", "-err_detect", "explode",
		"-protocol_whitelist", "fd", "-max_streams", "32", "-fd", "3", "-i", "fd:",
		"-map", "0:a", "-vn", "-sn", "-dn", "-c:a", "pcm_s16le", "-threads", "1", "-f", "null", "-")
	cmd.Dir = "/"
	cmd.Env = []string{"LC_ALL=C"}
	cmd.ExtraFiles = []*os.File{input.file}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	err = cmd.Run() // nil stdio uses /dev/null; no pipe or unbounded output.
	if unix.Fstat(fd, &after) != nil || !statStable(before, after) {
		return decoderInterrupted, errInspectionUncertain
	}
	if ctx.Err() != nil {
		return decoderInterrupted, ctx.Err()
	}
	if bounded.Err() != nil {
		return decoderBudget, nil
	}
	if err == nil {
		return decoderQualified, nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() == 125 {
		return decoderUnavailable, nil
	}
	if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		if status.Signal() == syscall.SIGXCPU {
			return decoderBudget, nil
		}
		return decoderInterrupted, nil
	}
	// FFmpeg can use the same normal exit status for a codec error, an
	// unsupported feature, or a resource failure. Without trusted evidence
	// of the cause, decoding is indeterminate, not a codec diagnosis.
	return decoderIndeterminate, nil
}

// Reopen the exact completed candidate through its retained directory, not
// through the writable original descriptor or an attacker-chosen pathname.
// The existing stage identity, readback and publication digest checks remain.
func qualifyDecodedCandidate(ctx context.Context, dir *os.File, name string, stage *os.File, q qualifiedMedia, allowProtected bool) (qualifiedMedia, error) {
	input, err := inspectIntentFile(dir, name)
	if err != nil || input == nil {
		return qualifiedMedia{}, errInspectionUncertain
	}
	defer input.close()
	var a, b unix.Stat_t
	if unix.Fstat(int(stage.Fd()), &a) != nil || unix.Fstat(int(input.file.Fd()), &b) != nil || !statStable(a, b) {
		return qualifiedMedia{}, errInspectionUncertain
	}
	result, err := validateDecoderFile(ctx, input)
	if err != nil {
		return qualifiedMedia{}, err
	}
	if result == decoderQualified {
		return q, nil
	}
	// Do not label a decoder failure as a verified ordinary acquisition.
	// Keep the existing protected-original schema while the qualification
	// model is reconciled; the log reason distinguishes the decoder outcome.
	slog.Warn("audio decoding not qualified", "reason", string(result))
	// The general qualification hold is truthful for an unknown exit cause
	// and for unavailable or interrupted execution. Reserve codec-specific
	// reasons for the independent inspectors and budget reasons for observed
	// deadlines or SIGXCPU. Use the same mapping for repair and retention.
	reason := errMediaHeld
	if result == decoderBudget {
		reason = errMediaInspectionLimit
	}
	if !allowProtected || q.tagStatus != "passthrough" {
		return qualifiedMedia{}, reason
	}
	q.protected = true
	q.protectedReason = failureReason(reason)
	return q, nil
}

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

var decoderOwner uint32

// The structure check and the decoding of a file each have this much time. It
// grows with the size, because a slow host may need minutes for a recording of
// many hours. The CPU limit in the decoder is the upper bound.
const (
	mediaCheckBase    = 5 * time.Minute
	mediaCheckRate    = 128 << 10 // bytes per second, a small part of what is usual
	mediaCheckMaximum = time.Hour
)

var mediaCheckLimit = func(size int64) time.Duration {
	return min(mediaCheckBase+time.Duration(size/mediaCheckRate)*time.Second, mediaCheckMaximum)
}

// inspectMediaWithin runs a structure check within its time. A check that runs
// out of it is a refusal like any other limit; only a stop is an interruption.
func inspectMediaWithin(ctx context.Context, limit time.Duration, inspect func(context.Context) (qualifiedMedia, error)) (qualifiedMedia, error) {
	bounded, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	q, e := inspect(bounded)
	if ctx.Err() != nil {
		return qualifiedMedia{}, ctx.Err()
	}
	if bounded.Err() != nil && !errors.Is(e, errInspectionUncertain) {
		noteUndecided(ctx)
		return qualifiedMedia{}, errMediaTime
	}
	return q, e
}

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
	if input == nil {
		return decoderInterrupted, errInspectionUncertain
	}
	return validateDecoderFileWithin(ctx, input, mediaCheckLimit(input.size))
}

// An input without a name is a temporary copy, see decodeRecipeCopy.
// The time starts once the decoder is free, so that a file does not lose its own
// time to the one before it.
func validateDecoderFileWithin(ctx context.Context, input *intentFile, wall time.Duration) (decoderOutcome, error) {
	if ctx.Err() != nil {
		return decoderInterrupted, ctx.Err()
	}
	if input == nil || input.file == nil || input.size <= 0 || input.size > maxEpisodeBytes || input.links > 1 {
		return decoderInterrupted, errInspectionUncertain
	}
	var before, after unix.Stat_t
	fd := int(input.file.Fd())
	flags, err := unix.FcntlInt(input.file.Fd(), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_ACCMODE != unix.O_RDONLY || unix.Fstat(fd, &before) != nil || before.Mode&unix.S_IFMT != unix.S_IFREG || before.Size != input.size || uint64(before.Nlink) != input.links || before.Uid != uint32(os.Geteuid()) {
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
	select {
	case decoderAdmission <- struct{}{}:
		defer func() { <-decoderAdmission }()
	case <-ctx.Done():
	}
	if ctx.Err() != nil {
		return decoderInterrupted, ctx.Err()
	}
	bounded, cancel := context.WithTimeout(ctx, wall)
	defer cancel()
	// Admission may have taken time. Do not start a child on a descriptor
	// whose identity or metadata changed while waiting for the permit.
	if unix.Fstat(fd, &after) != nil || !statStable(before, after) {
		return decoderInterrupted, errInspectionUncertain
	}
	cmd := decoderCommand(bounded, input.file)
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
func qualifyDecodedCandidate(ctx context.Context, dir *os.File, name string, stage *os.File, q qualifiedMedia, allowProtected bool) (_ qualifiedMedia, fault error) {
	defer func() { noteFault(ctx, fault) }()
	defer contained("decoded audio", errMediaHeld, &fault)
	checking("decoded audio")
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
	if !q.protected {
		// Otherwise the inspectors have refused the file already.
		noteUndecided(ctx)
	}
	// Do not label a decoder failure as a verified ordinary acquisition.
	// Keep the existing protected-original schema while the qualification
	// model is reconciled; the log reason distinguishes the decoder outcome.
	slog.Warn("audio could not be decoded completely", append(activityNames(ctx), "reason", string(result))...)
	// The general qualification hold is truthful for an unknown exit cause
	// and for unavailable or interrupted execution. Reserve codec-specific
	// reasons for the independent inspectors and budget reasons for observed
	// deadlines or SIGXCPU. Use the same mapping for repair and retention.
	reason := errMediaHeld
	if result == decoderBudget {
		reason = errMediaInspectionLimit
	}
	if !allowProtected || q.format == "" {
		return qualifiedMedia{}, reason
	}
	if !q.protected {
		// An earlier reason, such as a contradicted type, decides whether the
		// file may ever leave private storage and must not get lost.
		q.protected, q.protectedReason = true, failureReason(reason)
	}
	return q, nil
}

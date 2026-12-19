package podcairn

import (
	"context"
	"os"
	"os/exec"
	"syscall"
)

// The decoder launch contract. Native security reviews bind the exact bytes
// of this file: keep it limited to how the child is started.

// The runtime executable is part of the immutable image, not a configurable
// path or a command supplied by an operator, feed, or client. Only tests can
// replace this value (in a _test.go file).
var decoderExecutable = "/podcairn-ffmpeg"

// decoderCommand starts the fixed executable with fixed arguments. There is no
// PATH lookup, shell, ambient environment (only LC_ALL=C, so no LOCPATH or
// GCONV_PATH), inherited directory, input pathname, credentials, or output
// file. input becomes child descriptor 3.
func decoderCommand(ctx context.Context, input *os.File) *exec.Cmd {
	cmd := exec.CommandContext(ctx, decoderExecutable,
		"-nostdin", "-hide_banner", "-v", "error", "-xerror", "-max_error_rate", "0",
		"-abort_on", "empty_output_stream", "-threads", "1", "-filter_threads", "1",
		"-filter_complex_threads", "1", "-err_detect", "explode",
		"-protocol_whitelist", "fd", "-max_streams", "32", "-fd", "3", "-i", "fd:",
		"-map", "0:a", "-vn", "-sn", "-dn", "-c:a", "pcm_s16le", "-threads", "1", "-f", "null", "-")
	cmd.Dir = "/"
	cmd.Env = []string{"LC_ALL=C"}
	cmd.ExtraFiles = []*os.File{input}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	return cmd
}

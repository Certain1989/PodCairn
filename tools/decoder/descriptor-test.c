/* SPDX-License-Identifier: MIT
 * Native qualification only. The runtime image never contains this launcher.
 */
#define _GNU_SOURCE
#include <fcntl.h>
#include <unistd.h>
#include <sys/stat.h>

int main(void)
{
    struct stat input;
    int fd = open("/fixture", O_RDONLY | O_NOFOLLOW);
    if (fd < 0 || fstat(fd, &input) || !S_ISREG(input.st_mode)) return 125;
    if (fd != 3) {
        if (dup2(fd, 3) < 0) return 125;
        close(fd);
    }
    char *args[] = {"/podcairn-ffmpeg", "-nostdin", "-hide_banner", "-v", "error",
        "-xerror", "-max_error_rate", "0", "-abort_on", "empty_output_stream",
        "-threads", "1", "-filter_threads", "1", "-filter_complex_threads", "1",
        "-err_detect", "explode", "-protocol_whitelist", "fd", "-max_streams", "32",
        "-fd", "3", "-i", "fd:", "-map", "0:a", "-vn", "-sn", "-dn",
        "-c:a", "pcm_s16le", "-threads", "1", "-f", "null", "-", 0};
    char *env[] = {"LC_ALL=C", 0};
    execve(args[0], args, env);
    return 125;
}

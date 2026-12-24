/* SPDX-License-Identifier: MIT
 * Standalone FFmpeg CLI confinement, entered before any input is parsed.
 * No application/library linkage. Linux amd64/arm64 only.
 */
#ifndef PODCAIRN_FFMPEG_SANDBOX_H
#define PODCAIRN_FFMPEG_SANDBOX_H
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <unistd.h>
#include <dirent.h>
#include <linux/audit.h>
#include <linux/filter.h>
#include <linux/seccomp.h>
#include <linux/sched.h>
#include <sys/prctl.h>
#include <sys/resource.h>
#include <sys/stat.h>
#include <sys/syscall.h>

#if defined(__x86_64__) && !defined(__ILP32__)
#define PC_ARCH AUDIT_ARCH_X86_64
#elif defined(__aarch64__)
#define PC_ARCH AUDIT_ARCH_AARCH64
#else
#error Unsupported decoder architecture
#endif
#define PC_ALLOW BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_ALLOW)
#define PC_DENY BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_ERRNO|EPERM)
#define PC_NR BPF_STMT(BPF_LD|BPF_W|BPF_ABS, offsetof(struct seccomp_data,nr))
#define PC_ARG(n) BPF_STMT(BPF_LD|BPF_W|BPF_ABS, offsetof(struct seccomp_data,args[n]))
#define PC_ARG_HI(n) BPF_STMT(BPF_LD|BPF_W|BPF_ABS, offsetof(struct seccomp_data,args[n])+4)
#define PC_SYSCALL(n) BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, __NR_##n, 0, 1), PC_ALLOW
/* Restrict clones to threads sharing the current address space and signal
 * handlers. No process, namespace, pidfd, tracing or child exit signal. */
#define PC_THREAD_REQUIRED (CLONE_VM|CLONE_SIGHAND|CLONE_THREAD)
/* musl pthread_create also sets CLONE_DETACHED, ignored by legacy clone.
 * The required thread-sharing flags and all other restrictions still apply. */
#define PC_THREAD_ALLOWED (PC_THREAD_REQUIRED|CLONE_FS|CLONE_FILES|CLONE_SYSVSEM|CLONE_SETTLS|CLONE_PARENT_SETTID|CLONE_CHILD_CLEARTID|CLONE_CHILD_SETTID|CLONE_DETACHED)

static int pc_close_extra_fds(void)
{
#ifdef __NR_close_range
    if (syscall(__NR_close_range, 4U, UINT_MAX, 0U) == 0)
        return 0;
    if (errno != ENOSYS && errno != EPERM && errno != EINVAL)
        return -1;
#endif
    /* Existing Linux deployment may predate close_range. Enumerate only our
     * own descriptor table before confinement; fail closed if unavailable. */
    DIR *d = opendir("/proc/self/fd");
    if (!d) return -1;
    int own = dirfd(d), failed = 0;
    struct dirent *entry;
    for (;;) {
        errno = 0;
        entry = readdir(d);
        if (!entry) { if (errno) failed = 1; break; }
        char *end;
        long n = strtol(entry->d_name, &end, 10);
        if (*end || n < 4 || n > INT_MAX || n == own) continue;
        if (close((int)n) && errno != EBADF) { failed = 1; break; }
    }
    if (closedir(d)) failed = 1;
    return failed ? -1 : 0;
}

static int pc_limit(int resource, rlim_t maximum)
{
    struct rlimit old;
    if (getrlimit(resource, &old)) return -1;
    if (old.rlim_max < maximum) maximum = old.rlim_max;
    if (old.rlim_cur < maximum) maximum = old.rlim_cur;
    struct rlimit limit = {maximum, maximum};
    return setrlimit(resource, &limit);
}

/* RLIMIT_NPROC is deliberately left as inherited. Linux compares it with
 * every thread of the same user ID on the host, not with this process, so any
 * fixed value fails wherever other services share the ID. The filter admits
 * only threads of this process, whose stacks count towards RLIMIT_AS, and the
 * CPU limit and the parent's deadline end all of them. */
static int pc_decoder_confine(void)
{
    struct stat input;
    int flags = fcntl(3, F_GETFL);
    if (flags < 0 && errno != EBADF) return -1;
    if (flags >= 0 && ((flags & O_ACCMODE) != O_RDONLY ||
                        fstat(3, &input) || !S_ISREG(input.st_mode))) return -1;
    if (pc_close_extra_fds() ||
        pc_limit(RLIMIT_AS, 768UL*1024*1024) ||
        pc_limit(RLIMIT_CPU, 3600) ||
        pc_limit(RLIMIT_NOFILE, 32) || pc_limit(RLIMIT_FSIZE, 0) ||
        pc_limit(RLIMIT_CORE, 0) ||
        prctl(PR_SET_DUMPABLE, 0, 0, 0, 0) ||
        prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0)) return -1;
    struct sock_filter filter[] = {
        BPF_STMT(BPF_LD|BPF_W|BPF_ABS, offsetof(struct seccomp_data,arch)),
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, PC_ARCH, 1, 0),
        BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_KILL_PROCESS),
        PC_NR,
#ifdef __NR_clone3
        /* libc may try clone3 first; force the inspectable legacy flags. */
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, __NR_clone3, 0, 1),
        BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_ERRNO|ENOSYS),
#endif
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, __NR_clone, 0, 10),
        PC_ARG_HI(0),
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, 0, 1, 0),
        PC_DENY,
        PC_ARG(0),
        BPF_JUMP(BPF_JMP|BPF_JSET|BPF_K, (uint32_t)~PC_THREAD_ALLOWED, 4, 0),
        BPF_STMT(BPF_ALU|BPF_AND|BPF_K, PC_THREAD_REQUIRED),
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, PC_THREAD_REQUIRED, 0, 2),
        PC_ALLOW,
        PC_DENY,
        PC_DENY,
        PC_NR,
        /* fcntl is needed for FFmpeg's fd protocol, but not locks, leases,
         * signal ownership, file-status mutation or arbitrary commands. */
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, __NR_fcntl, 0, 6),
        PC_ARG(1),
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, F_DUPFD_CLOEXEC, 3, 0),
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, F_GETFD, 2, 0),
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, F_GETFL, 1, 0),
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, F_SETFD, 0, 1),
        PC_ALLOW,
        PC_NR,
        /* Only current-process affinity queries. */
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, __NR_sched_getaffinity, 0, 4),
        PC_ARG(0), BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, 0, 0, 1), PC_ALLOW, PC_DENY,
        PC_NR,
        PC_SYSCALL(read), PC_SYSCALL(write), PC_SYSCALL(readv), PC_SYSCALL(writev),
        PC_SYSCALL(pread64), PC_SYSCALL(lseek), PC_SYSCALL(close), PC_SYSCALL(fstat),
        PC_SYSCALL(mmap), PC_SYSCALL(munmap), PC_SYSCALL(mprotect), PC_SYSCALL(brk),
        PC_SYSCALL(mremap), PC_SYSCALL(madvise),
        PC_SYSCALL(rt_sigaction), PC_SYSCALL(rt_sigprocmask), PC_SYSCALL(rt_sigreturn),
        PC_SYSCALL(sigaltstack), PC_SYSCALL(futex), PC_SYSCALL(set_robust_list),
#ifdef __NR_rseq
        PC_SYSCALL(rseq),
#endif
        PC_SYSCALL(getpid), PC_SYSCALL(gettid), PC_SYSCALL(getuid), PC_SYSCALL(geteuid),
        PC_SYSCALL(getgid), PC_SYSCALL(getegid),
        PC_SYSCALL(clock_gettime), PC_SYSCALL(clock_nanosleep), PC_SYSCALL(nanosleep),
        PC_SYSCALL(gettimeofday), PC_SYSCALL(getrusage), PC_SYSCALL(sched_yield),
        PC_SYSCALL(getrandom), PC_SYSCALL(exit), PC_SYSCALL(exit_group),
        /* No path opens/stat, networking, exec, process inspection, signals
         * to other tasks, io_uring, shared-memory IPC, BPF or privilege calls. */
        PC_DENY,
    };
    struct sock_fprog program = {(unsigned short)(sizeof(filter)/sizeof(filter[0])), filter};
    return syscall(__NR_seccomp, SECCOMP_SET_MODE_FILTER,
                   SECCOMP_FILTER_FLAG_TSYNC, &program) == 0 ? 0 : -1;
}
#endif

#define _GNU_SOURCE
#include "sandbox.h"
#include <sys/socket.h>
#include <sys/mman.h>
#include <sys/wait.h>
#include <stdio.h>
#include <pthread.h>
#include <signal.h>
#include <string.h>
static void *check_thread(void *arg) { (void)arg; return (void *)(intptr_t)(socket(AF_INET, SOCK_STREAM, 0) < 0 && errno == EPERM); }
#define CHECK(x) do { if (!(x)) { const char message[] = "failed: " #x "\n"; write(2,message,sizeof(message)-1); return 1; } } while(0)
int main(int argc, char **argv) {
    if (argc != 2 || geteuid() == 0) return 2;
    int canary = open(argv[1],O_RDONLY); if (canary < 0) return 3;
    if (canary != 3 && dup2(canary,3) < 0) return 4;
    if (canary != 3) close(canary);
    int extra = fcntl(3,F_DUPFD,10); if (extra < 10) return 5;
    pid_t parent = getppid();
    CHECK(pc_decoder_confine() == 0);
    char data[8]; CHECK(read(3,data,sizeof(data)) > 0);
    CHECK(write(3,"x",1) < 0 && errno == EBADF);
    CHECK(read(extra,data,1) < 0 && errno == EBADF);
    CHECK(open(argv[1],O_RDONLY) < 0 && errno == EPERM);
    CHECK(open(argv[1],O_WRONLY) < 0 && errno == EPERM);
    CHECK(socket(AF_INET,SOCK_STREAM,0) < 0 && errno == EPERM);
    CHECK(socket(AF_UNIX,SOCK_STREAM,0) < 0 && errno == EPERM);
    CHECK(kill(parent,0) < 0 && errno == EPERM);
    CHECK(fork() < 0 && errno == EPERM);
    /* Legacy musl flag alone must not grant a process clone. */
    long child = syscall(__NR_clone, CLONE_DETACHED|SIGCHLD, 0, 0, 0, 0);
    if (child == 0) _exit(6);
    CHECK(child < 0 && errno == EPERM);
    char *args[]={"/bin/true",NULL}; char *env[]={NULL};
    CHECK(execve(args[0],args,env) < 0 && errno == EPERM);
    CHECK(mmap(NULL, 900UL*1024*1024, PROT_READ|PROT_WRITE, MAP_PRIVATE|MAP_ANONYMOUS,-1,0) == MAP_FAILED);
    pthread_t t; void *result; CHECK(pthread_create(&t,NULL,check_thread,NULL)==0); CHECK(pthread_join(t,&result)==0 && result==(void*)1);
    const char ok[]="sandbox canaries passed\n"; write(1,ok,sizeof(ok)-1); return 0;
}

package podcairn

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
)

// A program fault (a Go panic) while something foreign is checked must not
// concern more than that one file or document. The check then ends with
// errCheckFault. That is no result about the bytes, so it is never stored: a
// later start tries again, perhaps with a corrected program.
var errCheckFault = errors.New("a program fault ended the check")

// contained is deferred around the check of one thing. It turns a fault into an
// error of the kind with which that check refuses things.
func contained(what string, kind error, e *error) {
	if v := recover(); v != nil {
		logFault(what)
		*e = fmt.Errorf("%w: %w", kind, errCheckFault)
	}
}

// checking marks the beginning of such a check for tests, which force faults.
func checking(what string) {
	if f := faultProbe.Load(); f != nil {
		(*f)(what)
	}
}

var faultProbe atomic.Pointer[func(string)]

// logFault names the place in the program. The fault's own text stays out,
// because it can contain something private. It is called while the fault is
// being recovered.
func logFault(what string) {
	pc := make([]uintptr, 64)
	frames := runtime.CallersFrames(pc[:runtime.Callers(2, pc)])
	var place []string
	for raised := false; len(place) < 8; {
		f, more := frames.Next()
		if name := f.Function; strings.HasPrefix(name, "runtime.") {
			raised = raised || name == "runtime.gopanic"
		} else if raised {
			place = append(place, fmt.Sprintf("%s:%d", name[strings.LastIndexByte(name, '/')+1:], f.Line))
		}
		if !more {
			break
		}
	}
	slog.Error("a program fault was caught", "during", what, "place", strings.Join(place, " < "))
}

// stopOnFault is deferred in work whose state is unknown after a fault, such as
// a deletion. PodCairn stops as after an uncertain save, and the next start
// finishes or undoes what was begun. If a lock left behind keeps it from
// stopping, the process ends anyway.
func (c *catalogue) stopOnFault(what string) {
	if v := recover(); v != nil {
		logFault(what)
		c.requireRecovery()
		time.AfterFunc(faultStopLimit, func() {
			if !c.closed.Load() { // closing it is the end of an orderly stop
				os.Exit(1)
			}
		})
	}
}

const faultStopLimit = 30 * time.Second

// containRequests answers a request whose handler has a fault, and logs it. An
// answer that has begun is cut off, so that nobody takes it for complete.
func containRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := &begunWriter{ResponseWriter: w}
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if v == http.ErrAbortHandler {
				panic(v)
			}
			logFault("request")
			if p.begun {
				panic(http.ErrAbortHandler)
			}
			clear(w.Header())
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, faultText, http.StatusInternalServerError)
		}()
		next.ServeHTTP(p, r)
	})
}

const faultText = "This did not work because of a fault in PodCairn. The log says where. Try again, or look at the page Problems."

type begunWriter struct {
	http.ResponseWriter
	begun bool
}

func (p *begunWriter) Unwrap() http.ResponseWriter { return p.ResponseWriter }

func (p *begunWriter) WriteHeader(status int) {
	p.begun = p.begun || status >= 200
	p.ResponseWriter.WriteHeader(status)
}

func (p *begunWriter) Write(b []byte) (int, error) {
	p.begun = true
	return p.ResponseWriter.Write(b)
}

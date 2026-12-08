package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	"github.com/scrollodex/ResourceUtils/air2hugo/pkg/airtableclient"
	"github.com/scrollodex/ResourceUtils/air2hugo/pkg/buildit"
)

var (
	jobIsRunning   bool
	JobIsrunningMu sync.Mutex
)

// hugoTimeout limits how long a single hugo run may take.
const hugoTimeout = 15 * time.Minute

// describeExit explains how a child exited: exit code vs. killed by a signal
// (SIGKILL usually means the kernel OOM killer), plus its peak RSS.
func describeExit(ps *os.ProcessState) string {
	if ps == nil {
		return "no process state"
	}
	desc := fmt.Sprintf("exitcode=%d", ps.ExitCode())
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		desc += fmt.Sprintf(" killed-by-signal=%v", ws.Signal())
	}
	if ru, ok := ps.SysUsage().(*syscall.Rusage); ok {
		// Linux reports Maxrss in KiB.
		desc += fmt.Sprintf(" maxrss=%.1fMiB user=%v sys=%v",
			float64(ru.Maxrss)/1024, ps.UserTime().Round(time.Millisecond), ps.SystemTime().Round(time.Millisecond))
	}
	return desc
}

// Cite: https://stackoverflow.com/a/52793706/71978

func maybeStartJob(atc *airtableclient.AirClient) {
	JobIsrunningMu.Lock()
	start := !jobIsRunning
	jobIsRunning = true
	JobIsrunningMu.Unlock()
	if start {
		go func() {
			// Always clear the flag, even if theJob panics. Otherwise a single
			// failure leaves jobIsRunning=true forever and no build ever runs again.
			defer func() {
				JobIsrunningMu.Lock()
				jobIsRunning = false
				JobIsrunningMu.Unlock()
			}()
			// A panic in a goroutine would kill the whole server
			// (echo's Recover middleware only protects request handlers).
			defer func() {
				if r := recover(); r != nil {
					log.Printf("JOB PANIC: %v", r)
				}
			}()
			theJob("public/buildlog.txt", atc)
		}()
	} else {
		if debugFlag {
			log.Printf("Nope!\n")
		}
	}
}

func theJob(filename string, atc *airtableclient.AirClient) {

	startTime := time.Now()
	buildActive.Store(true)
	defer buildActive.Store(false)
	diagLog.Printf("JOB start. %s", memSnapshot())
	defer func() {
		diagLog.Printf("JOB end after %v. %s", time.Since(startTime).Round(time.Second), memSnapshot())
	}()

	// if filename's filesize is greater than 1mb, delete it and start fresh
	fi, err := os.Stat(filename)
	if err == nil {
		if fi.Size() > 1*1024*1024 {
			err = os.Remove(filename)
			if err != nil {
				log.Printf("Error deleting log file: %s", err)
			}
		}
	}

	f, err := os.OpenFile(filename, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0600)
	if err != nil {
		panic(err) // Ok to panic.
	}
	defer f.Close()
	log.SetOutput(f)
	// Point the logger back at stderr before f is closed (defers run LIFO),
	// so later log calls don't write to a closed file.
	defer log.SetOutput(os.Stderr)
	fmt.Fprintln(f)
	fmt.Fprintln(f)
	fmt.Fprintln(f)
	fmt.Fprintln(f, "==============================================")
	fmt.Fprintln(f, "==============================================")
	fmt.Fprintln(f, "==============================================")

	log.Println("RUNNING: ", startTime.Format("2006-01-02 3:4:5 PM"))

	// Refresh the data:

	log.Printf("AIRTABLE: Downloading data from Airtable\n")
	err = buildit.RefreshData(atc, debugFlag)
	// The Airtable data is garbage now. Free it and give the memory back to the
	// OS before hugo starts. Otherwise dyngo keeps ~230MiB resident during the
	// hugo run, and the 512MiB container is killed ("exited with code: 128").
	debug.FreeOSMemory()
	diagLog.Printf("JOB airtable done (err=%v). %s", err, memSnapshot())
	if err == nil {
		log.Println("AIRTABLE: DONE!")
	} else {
		log.Printf("...ERROR: %s", err)
		return
	}

	log.Printf("HUGO: Generating website")
	ctx, cancel := context.WithTimeout(context.Background(), hugoTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "hugo", "--noTimes")
	// --noTimes is required because DigitalOcean
	// GOGC=50 makes hugo's garbage collector run twice as often. Measured on
	// hugo-poly: peak RSS 430MiB -> 350MiB for ~14% more CPU. The container
	// has 512MiB and is killed (exit code 128) if it goes over.
	cmd.Env = append(os.Environ(), "GOGC=50")
	cmd.Stdout = f
	cmd.Stderr = f

	err = cmd.Start()
	if err != nil {
		log.Printf("hugo could not start: %v", err)
		diagLog.Printf("JOB hugo could not start: %v", err)
		return
	}
	diagLog.Printf("JOB hugo started pid=%d", cmd.Process.Pid)
	if err := cmd.Wait(); err != nil {
		log.Printf("hugo failed: %v", err)
	}
	diagLog.Printf("JOB hugo finished: %s", describeExit(cmd.ProcessState))

	endTime := time.Now()
	log.Println("DONE: ", startTime.Format("2006-01-02 3:4:5 PM"))
	log.Println("DONE: elapsed time: ", endTime.Sub(startTime).Round(time.Second/10))
	fmt.Fprintln(f, "==============================================")
	fmt.Fprintln(f, "==============================================")
	fmt.Fprintln(f, "==============================================")
	fmt.Fprintln(f)
	fmt.Fprintln(f)
	fmt.Fprintln(f)
}

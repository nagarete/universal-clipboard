package phone

import (
	"context"
	"errors"
	"log"
	"time"
)

var ErrWired = errors.New("phone connected by USB")

const (
	syncWindow   = 2 * time.Minute
	syncRetry    = 5 * time.Second
	lateRetry    = 15 * time.Second
	prepareRetry = 15 * time.Second
	wiredPoll    = 3 * time.Second
)

type Job struct {
	Fetch bool
	Text  string
	Late  bool
	since time.Time
}

func (j Job) pending() bool { return j.Fetch || j.Text != "" }

type OnDemand struct {
	Name   string
	Copies <-chan string
	Rings  <-chan struct{}
	Wired  func(context.Context) bool
	Visit  func(context.Context, Job) error
}

func (o OnDemand) Run(ctx context.Context) error {
	var job Job
	prepared := false
	attempt := time.NewTimer(0)
	defer attempt.Stop()
	wired := time.NewTicker(wiredPoll)
	defer wired.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case text, ok := <-o.Copies:
			if !ok {
				return errors.New("UClip stream closed")
			}
			job = Job{Text: text, since: time.Now()}
			attempt.Reset(0)
		case _, ok := <-o.Rings:
			if !ok {
				return errors.New("Bluetooth turned off")
			}
			job = Job{Fetch: true, since: time.Now()}
			attempt.Reset(0)
		case <-wired.C:
			if o.Wired(ctx) {
				return ErrWired
			}
		case <-attempt.C:
			if prepared && !job.pending() {
				continue
			}
			err := o.Visit(ctx, job)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err == nil {
				if !prepared {
					log.Printf("%s: ready, connecting only to sync a copy", o.Name)
				}
				prepared, job = true, Job{}
				continue
			}
			if job.pending() && !job.Late && time.Since(job.since) >= syncWindow {
				if job.Fetch {
					log.Printf("%s: copy not synced: %v", o.Name, err)
					job = Job{}
				} else {
					log.Printf("%s: %v, keeping the copy until the phone is reachable", o.Name, err)
					job.Late = true
				}
			}
			switch {
			case job.Late:
				attempt.Reset(lateRetry)
			case job.pending():
				attempt.Reset(syncRetry)
			case !prepared:
				attempt.Reset(prepareRetry)
			}
		}
	}
}

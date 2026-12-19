package phone

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type visits struct {
	mu   sync.Mutex
	fail error
	jobs []Job
}

func (v *visits) reset(fail error) []Job {
	synctest.Wait()
	v.mu.Lock()
	defer v.mu.Unlock()
	jobs := v.jobs
	v.jobs, v.fail = nil, fail
	return jobs
}

func (v *visits) visit(_ context.Context, job Job) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.jobs = append(v.jobs, Job{Fetch: job.Fetch, Text: job.Text, Late: job.Late})
	return v.fail
}

func startOnDemand(t *testing.T, v *visits) (chan<- string, chan<- struct{}, <-chan error) {
	copies, rings, done := make(chan string), make(chan struct{}), make(chan error, 1)
	o := OnDemand{Name: "test", Copies: copies, Rings: rings, Wired: func(context.Context) bool { return false }, Visit: v.visit}
	go func() { done <- o.Run(t.Context()) }()
	synctest.Wait()
	return copies, rings, done
}

func TestOnDemandOnlyConnectsToSync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := &visits{}
		copies, rings, _ := startOnDemand(t, v)
		time.Sleep(24 * time.Hour)
		copies <- "from the computer"
		synctest.Wait()
		time.Sleep(24 * time.Hour)
		rings <- struct{}{}
		if got, want := v.reset(nil), []Job{{}, {Text: "from the computer"}, {Fetch: true}}; !slices.Equal(got, want) {
			t.Fatalf("visited for %+v, want %+v", got, want)
		}
	})
}

func TestOnDemandRetriesOnlyTheNewestCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := &visits{}
		copies, rings, _ := startOnDemand(t, v)
		unreachable := errors.New("phone unreachable")
		v.reset(unreachable)
		rings <- struct{}{}
		v.reset(unreachable)
		copies <- "newer"
		time.Sleep(time.Minute)
		jobs := v.reset(unreachable)
		if len(jobs) < 5 || slices.ContainsFunc(jobs, func(j Job) bool { return j != Job{Text: "newer"} }) {
			t.Fatalf("retried %+v", jobs)
		}
	})
}

func TestOnDemandKeepsTheCopyWhileThePhoneIsUnreachable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := &visits{}
		copies, rings, _ := startOnDemand(t, v)
		unreachable := errors.New("phone unreachable")
		v.reset(unreachable)
		copies <- "waiting"
		time.Sleep(8 * time.Hour)
		v.reset(unreachable)
		time.Sleep(time.Hour)
		late := Job{Text: "waiting", Late: true}
		if jobs := v.reset(nil); len(jobs) < 60 || len(jobs) > 300 || slices.ContainsFunc(jobs, func(j Job) bool { return j != late }) {
			t.Fatalf("retried %d times in an hour: %+v", len(jobs), jobs)
		}
		time.Sleep(time.Hour)
		if jobs := v.reset(unreachable); !slices.Equal(jobs, []Job{late}) {
			t.Fatalf("delivered %+v after the phone returned", jobs)
		}

		rings <- struct{}{}
		time.Sleep(3 * time.Minute)
		v.reset(nil)
		time.Sleep(time.Hour)
		if jobs := v.reset(nil); len(jobs) != 0 {
			t.Fatalf("fetched an expired phone copy: %+v", jobs)
		}
	})
}

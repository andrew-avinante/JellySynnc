package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/andrew-avinante/JellySynnc/internal/config"
	"github.com/robfig/cron/v3"
	"github.com/spf13/cobra"
)

func TestParseSchedule(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for spec, want := range map[string]time.Duration{
		"30m": 30 * time.Minute, "@every 1h": time.Hour, "*/15 * * * *": 15 * time.Minute,
		"CRON_TZ=UTC 0 3 * * *": 3 * time.Hour, "@hourly": time.Hour,
	} {
		s, err := parseSchedule(spec)
		if err != nil {
			t.Fatal(spec, err)
		}
		if got := s.Next(now).Sub(now); got != want {
			t.Errorf("%q next in %v, want %v", spec, got, want)
		}
	}
	for _, spec := range []string{"", " ", "0s", "-1m", "1.1s", "@every 0s", "@every -1s", "TZ=UTC", "CRON_TZ=UTC @every 1ms", "60 * * * *", "* * * * * *"} {
		if _, err := parseSchedule(spec); err == nil {
			t.Errorf("accepted %q", spec)
		}
	}
}

func TestSchedulePrecedence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	cmd := &cobra.Command{}
	cmd.Flags().String("schedule", "", "")
	for _, tc := range []struct {
		yaml, env, flag string
		minutes         int
	}{
		{"", "", "", 15}, {"30m", "", "", 30}, {"30m", "20m", "", 20}, {"30m", "20m", "10m", 10},
	} {
		data := "target: {url: http://example.org, api_key: test}\nremotes: [{id: test}]\n"
		if tc.yaml != "" {
			data += "poll_interval: " + tc.yaml + "\n"
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("JELLYSYNNC_POLL_INTERVAL", tc.env)
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if tc.flag != "" {
			if err := cmd.Flags().Set("schedule", tc.flag); err != nil {
				t.Fatal(err)
			}
		}
		s, err := listenSchedule(cmd, cfg.GetPollInterval())
		if err != nil {
			t.Fatal(err)
		}
		now := time.Unix(0, 0)
		if got := s.Next(now).Sub(now); got != time.Duration(tc.minutes)*time.Minute {
			t.Errorf("%+v: got %v", tc, got)
		}
	}
}

func TestListenSkipsOverlapAndWaitsForShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		calls := 0
		release := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			listen(ctx, cron.Every(time.Second), func(ctx context.Context) error {
				calls++
				if calls == 1 {
					return errors.New("startup failed")
				}
				<-ctx.Done()
				<-release
				return ctx.Err()
			})
		}()
		synctest.Wait()
		if calls != 1 {
			t.Errorf("startup calls = %d", calls)
		}
		time.Sleep(3500 * time.Millisecond)
		synctest.Wait()
		if calls != 2 {
			t.Errorf("calls including blocked run = %d", calls)
		}
		cancel()
		synctest.Wait()
		select {
		case <-done:
			t.Error("returned before job finished")
		default:
		}
		close(release)
		<-done
	})
}

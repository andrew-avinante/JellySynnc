package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"os/signal"
	"strings"
	"syscall"
	"time"

	syncer "github.com/andrew-avinante/JellySynnc/internal/sync"
	"github.com/robfig/cron/v3"
	"github.com/spf13/cobra"
)

var listenCmd = &cobra.Command{
	Use:   "listen",
	Short: "Sync at startup and on a recurring schedule",
	Args:  cobra.NoArgs,
	RunE:  runListen,
}

func init() {
	listenCmd.Flags().String("schedule", "", "override poll_interval with a duration or five-field cron schedule")
	rootCmd.AddCommand(listenCmd)
}

func parseSchedule(spec string) (cron.Schedule, error) {
	spec = strings.TrimSpace(spec)
	// Validate the timezone prefix before passing it to the cron parser.
	body := spec
	if strings.HasPrefix(spec, "TZ=") || strings.HasPrefix(spec, "CRON_TZ=") {
		prefix, rest, ok := strings.Cut(spec, " ")
		if !ok || strings.HasSuffix(prefix, "=") {
			return nil, fmt.Errorf("expected a timezone and schedule")
		}
		body = strings.TrimSpace(rest)
	}
	// cron.Every silently rounds intervals to whole seconds.
	if strings.HasPrefix(body, "@every ") || !strings.ContainsAny(spec, " \t@") {
		interval, err := time.ParseDuration(strings.TrimPrefix(body, "@every "))
		if err != nil || interval < time.Second || interval%time.Second != 0 {
			return nil, fmt.Errorf("expected a positive whole-second duration or cron schedule")
		}
		if spec == body {
			return cron.Every(interval), nil
		}
	}
	return cron.ParseStandard(spec)
}

func listenSchedule(cmd *cobra.Command, spec string) (cron.Schedule, error) {
	if flag := cmd.Flags().Lookup("schedule"); flag != nil && flag.Changed {
		spec = flag.Value.String()
	}
	schedule, err := parseSchedule(spec)
	if err != nil {
		return nil, fmt.Errorf("invalid schedule %q: %w", spec, err)
	}
	return schedule, nil
}

func runListen(cmd *cobra.Command, args []string) error {
	cfg, database, err := setup(cfgFile)
	if err != nil {
		return err
	}
	defer database.Close()

	schedule, err := listenSchedule(cmd, cfg.GetPollInterval())
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	s := syncer.New(cfg, database)
	listen(ctx, schedule, s.Run)
	return nil
}

func listen(ctx context.Context, schedule cron.Schedule, sync func(context.Context) error) {
	job := cron.FuncJob(func() {
		if ctx.Err() != nil {
			return
		}
		if err := sync(ctx); err != nil && ctx.Err() == nil {
			slog.Error("sync failed", "err", err)
		}
	})
	job.Run()
	if ctx.Err() != nil {
		return
	}

	scheduler := cron.New(cron.WithChain(cron.SkipIfStillRunning(cron.DefaultLogger)))
	scheduler.Schedule(schedule, job)
	scheduler.Start()
	<-ctx.Done()
	<-scheduler.Stop().Done()
}

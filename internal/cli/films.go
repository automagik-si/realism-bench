package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
)

const filmsURLEnv = "REALISM_BENCH_FILMS_URL"

// filmsURLFromEnv returns nil when the setting is absent. A bad value stops the server: a typing
// mistake would otherwise look like a finished move while every film still came from here.
func filmsURLFromEnv(getenv func(string) string) (*url.URL, error) {
	raw := strings.TrimSpace(getenv(filmsURLEnv))
	if raw == "" {
		return nil, nil
	}
	u, err := server.ParseFilmsURL(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filmsURLEnv, err)
	}
	return u, nil
}

func cmdFilms(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("films", flag.ExitOnError)
	remote := fs.String("remote", "", "rclone remote and bucket, such as films:my-bucket; the remote and its keys come from RCLONE_CONFIG_* and AWS_* environment variables")
	apply := fs.Bool("apply", false, "copy the films and list them for the server (default: only print the plan)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *apply {
		if strings.TrimSpace(*remote) == "" {
			return errors.New("--apply needs --remote <remote:bucket>")
		}
		if _, err := exec.LookPath("rclone"); err != nil {
			return errors.New("rclone is not installed")
		}
	}
	store, err := runstore.OpenDefault()
	if err != nil {
		return err
	}
	return server.FilmSync{Store: store, Remote: *remote, Apply: *apply, Out: os.Stdout}.Run(ctx)
}

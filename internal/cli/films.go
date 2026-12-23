package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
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

// filmsRemote is an rclone remote and an R2 bucket name. rclone takes a name without a remote as a
// local folder, and the sync would then list films that never left this machine.
var filmsRemote = regexp.MustCompile(`^[A-Za-z0-9_]{2,}:[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)

func cmdFilms(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("films", flag.ExitOnError)
	remote := fs.String("remote", "", "rclone remote and bucket, such as films:my-bucket; the remote and its keys come from RCLONE_CONFIG_* and AWS_* environment variables")
	apply := fs.Bool("apply", false, "copy the films and list them for the server (default: only print the plan)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q; the bucket goes after --remote", fs.Arg(0))
	}
	if (*apply || *remote != "") && !filmsRemote.MatchString(*remote) {
		return errors.New("--remote must be <remote>:<bucket>, such as films:my-bucket")
	}
	if *apply {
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

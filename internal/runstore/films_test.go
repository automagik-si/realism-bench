package runstore

import (
	"strings"
	"testing"
	"time"
)

// The list accepts exactly the run folders that the store itself would load.
func TestFilmListRefusesOddRunFolders(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	film := StoredFilm{Size: 1, ModTime: time.Now(), SHA256: strings.Repeat("ab", 32)}
	load := func(name string) error {
		if err := st.SaveFilmList(map[string]StoredFilm{"task/run/showcase.mp4": film, name: film}); err != nil {
			t.Fatal(err)
		}
		_, err := st.LoadFilmList()
		return err
	}
	for _, ok := range []string{"task/other/showcase.mp4", "task/run..2/web/showcase.mp4"} {
		if err := load(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"../run/showcase.mp4", "/run/showcase.mp4", "task//showcase.mp4", "task/../showcase.mp4", "task/./showcase.mp4",
		"task/.quarantine-1/showcase.mp4", ".hidden/run/showcase.mp4", "task/run\\x/showcase.mp4",
		"  task/run/showcase.mp4", "task/run /showcase.mp4", "task/run/segments/seg_0.mp4", "showcase.mp4",
	} {
		if err := load(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

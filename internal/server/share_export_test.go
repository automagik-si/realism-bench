package server

import (
	"net/http"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// RunShareText gives the tests the title and text of a run under a scoring version that the public
// server does not use yet, with the words for its picture.
func (s *Server) RunShareText(b runstore.RunBundle, version string) (title, text, alt string, ok bool) {
	r, _ := http.NewRequest(http.MethodGet, "/", nil)
	tags, ok := s.runTags(r, b, version)
	return tags.Title, tags.Description, tags.Picture.Alt, ok
}

package server

import "github.com/automagik-si/realism-bench/v2/internal/runstore"

// RunShareText gives the tests the title and text of a run under a scoring version that the public
// server does not use yet.
func (s *Server) RunShareText(b runstore.RunBundle, version string) (title, text string, ok bool) {
	tags, ok := s.runTags(b, version)
	return tags.Title, tags.Description, ok
}

//go:build noui

package ui

import "errors"

// Server is a stub when `liv` is compiled with `-tags noui` (e.g., headless remote targets).
type Server struct{}

func NewServerWithContext(_ string, _ string, _ string, _ int) (*Server, error) {
	return nil, errors.New("web UI is omitted from this binary (built with -tags noui); run `liv ui` on your controller machine")
}

func (s *Server) URL() string  { return "" }
func (s *Server) Serve() error { return nil }
func (s *Server) Close() error { return nil }

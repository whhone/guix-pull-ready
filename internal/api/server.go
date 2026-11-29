// Package api implements the HTTP server, REST endpoints, content negotiation,
// and HTML dashboard for querying ready GNU Guix commits.
package api

import (
	_ "embed" // required for the //go:embed directive below
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"guix-pull-ready/internal/poller"
	"guix-pull-ready/internal/resolver"
	"guix-pull-ready/internal/store"
)

// Server exposes the HTTP API for querying ready Guix commits.
//
// Instances should be created via NewServer; store, logger, and mux are always
// non-nil, while poller is optional (may be nil when lazy version resolution is
// disabled).
type Server struct {
	store  *store.Store   // non-nil
	logger *slog.Logger   // non-nil
	mux    *http.ServeMux // non-nil
	poller *poller.Poller // may be nil
}

// NewServer constructs an HTTP API server backed by the given Store and Poller.
//
// st and logger must be non-nil. p may be nil to disable on-demand package
// version resolution.
func NewServer(st *store.Store, logger *slog.Logger, p *poller.Poller) *Server {
	s := &Server{
		store:  st,
		logger: logger,
		mux:    http.NewServeMux(),
		poller: p,
	}
	s.registerRoutes()
	return s
}

// Ensure *Server implements http.Handler at compile time.
var _ http.Handler = (*Server)(nil)

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Accept")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("/", s.handleIndex)
	s.mux.HandleFunc("/favicon.ico", s.handleFavicon)
	s.mux.HandleFunc("/robots.txt", s.handleRobotsTxt)
	s.mux.HandleFunc("/channels.scm", s.handleChannelsSCM)
	s.mux.HandleFunc("/packages/", s.handlePackageStatus)
	s.mux.HandleFunc("/substitutes/", s.handleSubstitutes)
}

//go:embed static/favicon.svg
var faviconSVG []byte

//go:embed static/robots.txt
var robotsTxt []byte

// handleFavicon serves the SVG favicon with long-lived caching.
func (s *Server) handleFavicon(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=604800, immutable")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(faviconSVG)
}

// handleRobotsTxt serves robots.txt allowing only the root page ("/") to be crawled.
func (s *Server) handleRobotsTxt(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(robotsTxt)
	}
}

// handleChannelsSCM returns a ready-to-use Guix channels.scm snippet with evaluation metadata comments.
func (s *Server) handleChannelsSCM(w http.ResponseWriter, r *http.Request) {
	res, err := s.resolveRequest(r)
	if err != nil {
		s.writeResolveError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/x-scheme; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, resolver.FormatChannelsSCM(res))
}

// handleIndex serves the HTML overview page ("/") with the ready commit and copyable commands.
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	snap := s.store.Snapshot()
	baseURL := detectBaseURL(r)
	reqSystem := strings.TrimSpace(r.URL.Query().Get("system"))
	st := buildDashboardState(baseURL, snap, reqSystem)
	st.RequireNonguix = hasAdditionalChannel(r, "nonguix")

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, renderHTMLDashboard(st))
}

// handlePackageStatus serves the HTML package status page ("/packages/<package-name>")
// displaying evaluation history, Latest Ready availability, and newest ready commit for a package.
func (s *Server) handlePackageStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	rawSpec := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/packages/"))
	if rawSpec == "" || strings.Contains(rawSpec, "/") {
		http.NotFound(w, r)
		return
	}

	snap := s.store.Snapshot()
	baseURL := detectBaseURL(r)
	reqSystem := strings.TrimSpace(r.URL.Query().Get("system"))
	requireNonguix := hasAdditionalChannel(r, "nonguix")

	activeSystem := selectActiveSystem(snap, reqSystem)
	if s.poller != nil && snap != nil {
		// Asynchronously populate version strings in the background if this package has multiple jobs.
		s.poller.TriggerSpecVersionResolution(activeSystem, rawSpec, resolver.SupportedAdditionalChannels...)
	}

	st := buildPackagePageState(baseURL, snap, rawSpec, reqSystem, requireNonguix)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if !st.TrackedInGuix && !st.TrackedInNonguix {
		w.WriteHeader(http.StatusNotFound)
	}
	_, _ = io.WriteString(w, renderHTMLPackagePage(st))
}

// handleSubstitutes serves the HTML evaluation details page ("/substitutes/<server-name>/evaluations/<id>")
// displaying evaluation metadata, job breakdown, and package statuses for that substitute server's evaluation.
func (s *Server) handleSubstitutes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	rest := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/substitutes/"))
	parts := strings.Split(rest, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] != "evaluations" || parts[2] == "" {
		http.NotFound(w, r)
		return
	}
	serverName := parts[0]
	evalID, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || evalID <= 0 {
		http.NotFound(w, r)
		return
	}

	snap := s.store.Snapshot()
	channel, ok := resolveSubstituteChannel(snap, serverName)
	if !ok {
		http.NotFound(w, r)
		return
	}

	baseURL := detectBaseURL(r)
	reqSystem := strings.TrimSpace(r.URL.Query().Get("system"))
	requireNonguix := hasAdditionalChannel(r, "nonguix")

	activeSystem := selectActiveSystem(snap, reqSystem)
	if s.poller != nil && snap != nil {
		evalChannel := channel
		if channel == "guix" {
			foundMaster := false
			for _, ev := range snap.Evaluations {
				if ev.ID == evalID {
					foundMaster = true
					break
				}
			}
			if !foundMaster {
				for _, ev := range snap.ChannelEvaluations[store.GuixJobsetChannel] {
					if ev.ID == evalID {
						evalChannel = store.GuixJobsetChannel
						break
					}
				}
			}
		}
		// Asynchronously populate uncached multi-job versions in the background so the page renders instantaneously.
		s.poller.TriggerEvalVersionResolution(evalChannel, evalID, activeSystem, 60)
	}

	st := buildEvaluationPageState(baseURL, snap, channel, serverName, evalID, reqSystem, requireNonguix)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if !st.Found {
		w.WriteHeader(http.StatusNotFound)
	}
	_, _ = io.WriteString(w, renderHTMLEvaluationPage(st))
}

func resolveSubstituteChannel(snap *store.Snapshot, serverName string) (string, bool) {
	if serverName == "ci.guix.gnu.org" {
		return "guix", true
	}
	if serverName == "cuirass.nonguix.org" {
		return "nonguix", true
	}
	if snap != nil {
		if serverHost(snap.ServerURL) == serverName {
			return "guix", true
		}
		for ch, rawURL := range snap.ChannelServerURLs {
			if serverHost(rawURL) == serverName {
				return ch, true
			}
		}
	}
	return "", false
}

func hasAdditionalChannel(r *http.Request, target string) bool {
	channels, err := resolver.NormalizeAdditionalChannels(r.URL.Query()["additional_channels"])
	if err != nil {
		return false
	}
	for _, ch := range channels {
		if ch == target {
			return true
		}
	}
	return false
}

// resolveRequest parses query parameters, triggers lazy version resolution if any
// multi-version packages are queried, and runs the resolver against the latest in-memory Snapshot.
func (s *Server) resolveRequest(r *http.Request) (*resolver.Result, error) {
	if r.Method != http.MethodGet {
		return nil, fmt.Errorf("method %s not allowed", r.Method)
	}

	snap := s.store.Snapshot()
	if snap == nil || len(snap.Evaluations) == 0 {
		return nil, resolver.ErrNoEvaluations
	}

	qParams := r.URL.Query()
	sys := strings.TrimSpace(qParams.Get("system"))
	if sys == "" {
		sys = defaultSystem(snap)
	}

	q := resolver.Query{
		System:      sys,
		Limit:       parseIntParam(qParams.Get("limit"), 40, 1, 100),
		MaxPending:  parseIntParam(qParams.Get("max_pending"), 0, 0, 100000),
		AllowFailed: parseBoolParam(qParams.Get("allow_failed")),
	}

	for _, v := range qParams["pkgs"] {
		if strings.TrimSpace(v) != "" {
			q.Packages = append(q.Packages, v)
		}
	}
	for _, v := range qParams["additional_channels"] {
		if strings.TrimSpace(v) != "" {
			q.AdditionalChannels = append(q.AdditionalChannels, v)
		}
	}

	addChannels, err := resolver.NormalizeAdditionalChannels(q.AdditionalChannels)
	if err != nil {
		return nil, err
	}
	q.AdditionalChannels = addChannels

	if len(q.Packages) > 0 && s.poller != nil {
		s.poller.ResolveMissingVersions(r.Context(), q.System, q.Packages, addChannels...)
		snap = s.store.Snapshot()
	}

	return resolver.Resolve(snap, q)
}

// writeResolveError maps resolver domain errors to appropriate HTTP status codes:
//   - ErrNoEvaluations     -> 503 Service Unavailable (cache still warming up)
//   - ErrNoTrackedPackages -> 422 Unprocessable Entity (none of the requested packages exist on CI)
//   - ErrNoReadyEvaluation -> 404 Not Found (no evaluation within the window met criteria)
//   - Other input errors   -> 400 Bad Request
func (s *Server) writeResolveError(w http.ResponseWriter, r *http.Request, err error) {
	code := http.StatusNotFound
	switch {
	case errors.Is(err, resolver.ErrNoEvaluations):
		code = http.StatusServiceUnavailable
	case errors.Is(err, resolver.ErrNoTrackedPackages):
		code = http.StatusUnprocessableEntity
	case errors.Is(err, resolver.ErrNoReadyEvaluation):
		code = http.StatusNotFound
	default:
		code = http.StatusBadRequest
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	_, _ = fmt.Fprintf(w, "error: %s\n", err.Error())
}

func defaultSystem(snap *store.Snapshot) string {
	if snap != nil && len(snap.Systems) > 0 {
		return snap.Systems[0]
	}
	return "x86_64-linux"
}

// detectBaseURL reconstructs the public scheme and host from reverse-proxy headers
// (such as X-Forwarded-Proto from Cloudflare Tunnel or Caddy) so CLI usage examples
// rendered in the dashboard match the public URL visited by the user.
func detectBaseURL(r *http.Request) string {
	scheme := "http"
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		scheme = proto
	} else if r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	if host == "" {
		host = "localhost:8080"
	}
	return scheme + "://" + host
}

func parseIntParam(val string, defVal, minVal, maxVal int) int {
	val = strings.TrimSpace(val)
	if val == "" {
		return defVal
	}
	n, err := strconv.Atoi(val)
	if err != nil {
		return defVal
	}
	if n < minVal {
		return minVal
	}
	if n > maxVal {
		return maxVal
	}
	return n
}

func parseBoolParam(val string) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

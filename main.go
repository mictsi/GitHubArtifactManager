package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"time"
)

var version = "2.1.1"

//go:embed static/*
var assets embed.FS

type server struct {
	inventory        *inventory
	localToken, host string
	defaultOrg       string
}

func jsonReply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Print("Response interrupted")
	}
}
func fail(w http.ResponseWriter, code int, message string) {
	jsonReply(w, code, map[string]string{"error": message})
}
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if ct := strings.Split(r.Header.Get("Content-Type"), ";")[0]; ct != "application/json" {
		fail(w, 415, "JSON content required")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		fail(w, 400, "Invalid JSON request")
		return false
	}
	return true
}
func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
	if r.Host != s.host {
		fail(w, 403, "Invalid local host")
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+s.host {
		fail(w, 403, "Invalid origin")
		return
	}
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		fail(w, 403, "Cross-site requests denied")
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/") {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Local-Token")), []byte(s.localToken)) != 1 {
			fail(w, 403, "Invalid local session")
			return
		}
		path := r.URL.Path
		expected := http.MethodPost
		if path == "/api/status" || path == "/api/inventory" {
			expected = http.MethodGet
		}
		if r.Method != expected {
			h.Set("Allow", expected)
			fail(w, 405, "Method not allowed")
			return
		}
		i := s.inventory
		var err error
		switch path {
		case "/api/status":
			jsonReply(w, 200, i.status())
			return
		case "/api/inventory":
			jsonReply(w, 200, i.snapshot())
			return
		case "/api/connect":
			var req struct {
				Token string `json:"token"`
			}
			if !decode(w, r, &req) {
				return
			}
			err = i.connect(r.Context(), req.Token)
		case "/api/connect-gh":
			if !decode(w, r, &struct{}{}) {
				return
			}
			err = i.connectCLI(r.Context())
		case "/api/logout":
			if !decode(w, r, &struct{}{}) {
				return
			}
			err = i.logout()
		case "/api/scan":
			var req struct {
				Kind  string `json:"kind"`
				Owner string `json:"owner"`
			}
			if !decode(w, r, &req) {
				return
			}
			err = i.startScan(req.Kind, req.Owner)
		case "/api/delete":
			var req struct {
				Keys         []string `json:"keys"`
				Generation   uint64   `json:"generation"`
				Confirmation string   `json:"confirmation"`
			}
			if !decode(w, r, &req) {
				return
			}
			err = i.startDelete(req.Keys, req.Generation, req.Confirmation)
		case "/api/run":
			var req struct {
				Key string `json:"key"`
			}
			if !decode(w, r, &req) {
				return
			}
			var data json.RawMessage
			data, err = i.run(r.Context(), req.Key)
			if err == nil {
				jsonReply(w, 200, data)
				return
			}
		default:
			fail(w, 404, "Not found")
			return
		}
		if err != nil {
			fail(w, 409, err.Error())
			return
		}
		jsonReply(w, 200, i.status())
		return
	}
	if r.Method != http.MethodGet {
		fail(w, 405, "Method not allowed")
		return
	}
	var file, ct string
	switch r.URL.Path {
	case "/":
		file = "index.html"
		ct = "text/html; charset=utf-8"
	case "/style.css":
		file = "style.css"
		ct = "text/css; charset=utf-8"
	case "/app.js":
		file = "app.js"
		ct = "application/javascript; charset=utf-8"
	default:
		fail(w, 404, "Not found")
		return
	}
	b, err := assets.ReadFile("static/" + file)
	if err != nil {
		fail(w, 500, "Embedded resource unavailable")
		return
	}
	if file == "index.html" {
		b = []byte(strings.NewReplacer("__LOCAL_TOKEN__", s.localToken, "__DEFAULT_ORG__", s.defaultOrg, "__VERSION__", version).Replace(string(b)))
	}
	h.Set("Content-Type", ct)
	_, _ = w.Write(b)
}
func openBrowser(address string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", address)
	case "darwin":
		cmd = exec.Command("open", address)
	default:
		cmd = exec.Command("xdg-open", address)
	}
	if err := cmd.Start(); err != nil {
		log.Printf("Open this URL in your browser: %s", address)
		return
	}
	go func() { _ = cmd.Wait() }()
}
func run() error {
	port := flag.Int("port", 0, "Loopback port (0 selects an available port)")
	noBrowser := flag.Bool("no-browser", false, "Do not automatically open browser")
	defaultOrg := flag.String("org", "", "Pre-fill organization login (does not start a scan)")
	useCLI := flag.Bool("gh", false, "Authenticate using the existing GitHub CLI login (optional CLI required)")
	showVersion := flag.Bool("version", false, "Print version")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return nil
	}
	if *defaultOrg != "" && !orgPattern.MatchString(*defaultOrg) {
		return fmt.Errorf("invalid organization login")
	}
	if *port < 0 || *port > 65535 {
		return fmt.Errorf("invalid port")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		return err
	}
	defer listener.Close()
	inv := newInventory(ctx)
	if *useCLI {
		err = inv.connectCLI(ctx)
		if err != nil {
			log.Printf("GitHub CLI authentication failed: %s", err)
		}
	} else if token, source := environmentToken(); token != "" {
		if err = inv.connect(ctx, token); err != nil {
			log.Printf("%s authentication failed: %s", source, err)
		}
	}
	address := listener.Addr().String()
	srv := &http.Server{Handler: &server{inventory: inv, localToken: hex.EncodeToString(secret[:]), host: address, defaultOrg: *defaultOrg}, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 90 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 32 << 10}
	url := "http://" + address + "/"
	log.Printf("GitHub Artifact Manager %s — %s (Ctrl+C to stop)", version, url)
	if !*noBrowser {
		openBrowser(url)
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	if err = srv.Serve(listener); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}
func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

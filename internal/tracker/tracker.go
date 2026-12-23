package tracker

import (
	"bufio"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"

	_ "modernc.org/sqlite" // Pure Go SQLite (Zero-CGO)
)

var (
	MaxPeers          = 50
	GlobalRateLimiter = NewRateLimiter(5.0, 10.0, 10000) // 5 req/sec, 10 burst

	// Version is reported by IndexHandler. main sets it from the ldflags-embedded
	// build version before registering routes; "dev" is the fallback.
	Version = "dev"
)

func loadEnv() {
	// Try current dir and then /usr/local/bin/ (for Docker)
	paths := []string{".env.local", "/usr/local/bin/.env.local"}
	var f *os.File
	var err error

	found := ""
	for _, p := range paths {
		f, err = os.Open(p)
		if err == nil {
			found = p
			break
		}
	}

	if f == nil {
		log.Println("WARNING: No .env.local found. Environment variables must be set manually.")
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	count := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) == 2 {
			key := strings.TrimSpace(parts[0])
			val := strings.TrimSpace(parts[1])
			if os.Getenv(key) == "" {
				os.Setenv(key, val)
				count++
			}
		}
	}
	if err := scanner.Err(); err != nil {
		log.Printf("WARNING: error reading %s: %v", found, err)
	}
	log.Printf("Loaded %d variables from %s", count, found)
}

func InitConfig() {
	loadEnv()

	if mp := os.Getenv("MAX_PEERS"); mp != "" {
		if n, err := strconv.Atoi(mp); err == nil && n > 0 {
			MaxPeers = n
		}
	}
}

func IndexHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	fmt.Fprintf(w, "Weightless Tracker %s", Version)
}

func HealthHandler(w http.ResponseWriter, _ *http.Request) {
	if err := DB.Ping(); err != nil {
		http.Error(w, "Database unreachable", http.StatusServiceUnavailable)
		return
	}
	fmt.Fprint(w, "OK")
}

// CheckConfig refuses a configuration that is not safe to serve with.
func CheckConfig() error {
	if registryKey() == "" {
		return errors.New("REGISTRY_KEY is not set: anyone could delete and permanently block releases. Set it to a long random value, for example from `openssl rand -hex 32`")
	}
	return nil
}

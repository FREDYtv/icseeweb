package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

const apiUser = "icseebridge"

// Пароль внутреннего API: новый при каждом запуске, на диск не пишется.
var apiPass = randomHex(24)

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// securityOverride передаётся go2rtc вторым -c и перекрывает настройки из файла.
func securityOverride() string {
	return fmt.Sprintf(`{"api":{"listen":"127.0.0.1:1985","username":"%s","password":"%s","local_auth":true,"origin":""}}`, apiUser, apiPass)
}

var allowedOrigins = map[string]bool{
	"https://fredytv.github.io": true,
	"http://127.0.0.1:1984":     true,
	"http://localhost:1984":     true,
}

var allowedAPI = map[string]bool{
	"/api": true, "/api/streams": true, "/api/frame.jpeg": true,
	"/api/ws": true, "/api/xiaomi": true,
}

func allowed(r *http.Request) bool {
	// Проверка Host защищает от DNS rebinding.
	if r.Host != "127.0.0.1:1984" && r.Host != "localhost:1984" {
		return false
	}
	if o := r.Header.Get("Origin"); o != "" && !allowedOrigins[o] {
		return false
	}
	p := r.URL.Path
	if p == "/api" || strings.HasPrefix(p, "/api/") {
		return allowedAPI[p]
	}
	return true // статические страницы go2rtc (add.html и т. п.)
}

func newGuard(target *url.URL) http.Handler {
	rp := httputil.NewSingleHostReverseProxy(target)
	original := rp.Director
	rp.Director = func(r *http.Request) {
		original(r)
		r.Host = target.Host
		r.Header.Del("Origin")
		r.SetBasicAuth(apiUser, apiPass)
	}
	rp.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		writeCORSHeaders(w.Header(), r.Header.Get("Origin"))
		http.Error(w, "Локальный мост ещё запускается", http.StatusBadGateway)
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowed(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		origin := r.Header.Get("Origin")
		if r.Method == http.MethodOptions {
			writeCORSHeaders(w.Header(), origin)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		proxy := *rp
		proxy.ModifyResponse = func(res *http.Response) error {
			writeCORSHeaders(res.Header, origin)
			return nil
		}
		proxy.ServeHTTP(w, r)
	})
}

func writeCORSHeaders(h http.Header, origin string) {
	h.Del("Access-Control-Allow-Origin")
	if allowedOrigins[origin] {
		h.Set("Access-Control-Allow-Origin", origin)
		h.Set("Access-Control-Allow-Private-Network", "true")
	}
	h.Set("Vary", "Origin")
	h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Content-Type, Range")
	h.Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, Content-Type")
	h.Set("Access-Control-Max-Age", "86400")
}

package web

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type loginData struct {
	Error string
	Next  string
	Open  bool
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))
	if s.auth.open || s.auth.hasSession(r) {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	s.rd.Page(w, r, http.StatusOK, "auth/login", Page{Title: "Sign in", Data: loginData{Next: next}})
}

func (s *Server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.PostFormValue("next"))
	if s.auth.open {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	ip := s.clientIP(r)
	if ok, wait := s.auth.limiter.allow(ip); !ok {
		secs := int(wait/time.Second) + 1
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		s.rd.Page(w, r, http.StatusTooManyRequests, "auth/login", Page{Title: "Sign in", Data: loginData{
			Next: next, Error: "Too many wrong passwords. Try again in " + waitText(wait) + ".",
		}})
		return
	}
	if !s.auth.checkPassword(r.PostFormValue("password")) {
		s.auth.limiter.fail(ip)
		s.rd.Page(w, r, http.StatusUnauthorized, "auth/login", Page{Title: "Sign in", Data: loginData{Next: next, Error: "That password is not right."}})
		return
	}
	s.auth.limiter.reset(ip)
	val, exp := s.auth.newSession()
	http.SetCookie(w, s.auth.cookie(sessionCookie, val, exp, true))
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func waitText(d time.Duration) string {
	if d >= time.Minute {
		m := int(d.Round(time.Minute) / time.Minute)
		if m == 1 {
			return "1 minute"
		}
		return strconv.Itoa(m) + " minutes"
	}
	return strconv.Itoa(int(d/time.Second)+1) + " seconds"
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, s.auth.cookie(sessionCookie, "", time.Time{}, true))
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// redirectTo sends a finished form post to dest (a path on this site).
func redirectTo(w http.ResponseWriter, r *http.Request, dest string) {
	if !strings.HasPrefix(dest, "/") || strings.HasPrefix(dest, "//") {
		dest = "/"
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

func qs(kv ...string) string {
	v := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] != "" {
			v.Set(kv[i], kv[i+1])
		}
	}
	return v.Encode()
}

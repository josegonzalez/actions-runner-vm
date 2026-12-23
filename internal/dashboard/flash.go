package dashboard

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
)

// FlashKind is the style of a flash message.
type FlashKind string

// The kinds of flash message.
const (
	FlashSuccess FlashKind = "success"
	FlashError   FlashKind = "error"
)

// Flash is a message shown once, on the next page the browser loads,
// usually after a form redirects.
type Flash struct {
	Kind    FlashKind `json:"k"`
	Message string    `json:"m"`
}

// FlashCookie is the name of the cookie that carries flash messages.
const FlashCookie = "flash"

// Flash limits, so the cookie stays small.
const (
	maxFlashes        = 4
	maxFlashMessage   = 300
	flashCookieMaxAge = 300
)

// Flasher stores flash messages in a cookie signed with a key that is made
// when the server starts, so another site can't make a page show its text.
type Flasher struct {
	key    []byte
	secure bool
}

// NewFlasher returns a Flasher signing with key. secure marks the cookie
// Secure, for servers that serve HTTPS.
func NewFlasher(key []byte, secure bool) *Flasher {
	return &Flasher{key: key, secure: secure}
}

func (f *Flasher) sign(payload string) string {
	m := hmac.New(sha256.New, f.key)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (f *Flasher) read(r *http.Request) []Flash {
	c, err := r.Cookie(FlashCookie)
	if err != nil {
		return nil
	}
	return f.decode(c.Value)
}

func (f *Flasher) decode(value string) []Flash {
	payload, sig, ok := strings.Cut(value, ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(f.sign(payload))) {
		return nil
	}
	b, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil
	}
	var fl []Flash
	if json.Unmarshal(b, &fl) != nil || len(fl) > maxFlashes {
		return nil
	}
	return fl
}

// pending returns the messages this response already sets, and takes the
// flash cookie out of its headers. ok is false when it sets none, so the
// request's messages still stand.
func (f *Flasher) pending(w http.ResponseWriter) (list []Flash, ok bool) {
	h := w.Header()
	var keep []string
	for _, v := range h.Values("Set-Cookie") {
		c, err := http.ParseSetCookie(v)
		if err != nil || c.Name != FlashCookie {
			keep = append(keep, v)
			continue
		}
		list, ok = nil, true
		if c.MaxAge >= 0 && c.Value != "" {
			list = f.decode(c.Value)
		}
	}
	if ok {
		h.Del("Set-Cookie")
		for _, v := range keep {
			h.Add("Set-Cookie", v)
		}
	}
	return list, ok
}

// Add queues a message for the next page this browser loads. Several can
// be added while handling one request.
func (f *Flasher) Add(w http.ResponseWriter, r *http.Request, fl Flash) {
	if fl.Kind != FlashSuccess {
		fl.Kind = FlashError
	}
	if len(fl.Message) > maxFlashMessage {
		fl.Message = strings.ToValidUTF8(fl.Message[:maxFlashMessage], "")
	}
	list, ok := f.pending(w)
	if !ok {
		list = f.read(r)
	}
	list = append(list, fl)
	if len(list) > maxFlashes {
		list = list[len(list)-maxFlashes:]
	}
	b, _ := json.Marshal(list)
	payload := base64.RawURLEncoding.EncodeToString(b)
	http.SetCookie(w, f.cookie(payload+"."+f.sign(payload), flashCookieMaxAge))
}

// Take returns the queued messages, including any added while handling
// this request, and clears them.
func (f *Flasher) Take(w http.ResponseWriter, r *http.Request) []Flash {
	_, err := r.Cookie(FlashCookie)
	list, added := f.pending(w)
	if !added {
		list = f.read(r)
	}
	if err == nil || added {
		http.SetCookie(w, f.cookie("", -1))
	}
	return list
}

func (f *Flasher) cookie(value string, maxAge int) *http.Cookie {
	return &http.Cookie{ //nolint:gosec // Secure follows api.tls.enabled, since a browser drops a Secure cookie sent over http://
		Name:     FlashCookie,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   f.secure,
		SameSite: http.SameSiteLaxMode,
	}
}

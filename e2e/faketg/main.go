// Command faketg stands in for api.telegram.org in the end-to-end test
// (package e2e): the docker-compose stack of the bot runs against it
// unchanged, the name resolving to this container and its certificate
// trusted through SSL_CERT_FILE.
//
// At start-up it makes a CA and a certificate for api.telegram.org, and
// writes the CA to /certs/ca.pem for the bot. Then it serves
//
//   - the Bot API over HTTPS on :443: getUpdates (long polling over the
//     updates queued by the test, the confirmed ones dropped by offset),
//     getMe, sendMessage and editMessage* (messages numbered as Telegram
//     does), and every other method answered with true;
//   - a control API over HTTP on :8080 for the test, which plays the people:
//     POST /send {"from","text","lang"} a message, POST /press
//     {"from","message_id","data","lang"} a button, GET /log?since=N what the
//     bot did (every call but getUpdates, numbered).
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxPoll bounds one getUpdates long poll.
const maxPoll = 25 * time.Second

// Entry is one call of the bot.
type Entry struct {
	Seq       int               `json:"seq"`
	Method    string            `json:"method"`
	ChatID    int64             `json:"chat_id,omitempty"`
	MessageID int               `json:"message_id,omitempty"`
	Text      string            `json:"text,omitempty"`
	Markup    json.RawMessage   `json:"reply_markup,omitempty"`
	Fields    map[string]string `json:"fields,omitempty"`
}

type server struct {
	mu      sync.Mutex
	updates []map[string]any
	wake    chan struct{} // closed when an update is queued
	nextUpd int64
	nextMsg int
	log     []Entry
}

func newServer() *server {
	return &server{wake: make(chan struct{}), nextUpd: 500, nextMsg: 100}
}

func reply(w http.ResponseWriter, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
}

func chat(id int64) map[string]any {
	return map[string]any{"id": id, "type": "private", "first_name": "Tester"}
}

func user(id int64, lang string) map[string]any {
	if lang == "" {
		lang = "en"
	}
	return map[string]any{"id": id, "is_bot": false, "first_name": "Tester", "language_code": lang}
}

func message(id int, chatID int64, text string) map[string]any {
	return map[string]any{"message_id": id, "date": time.Now().Unix(), "text": text, "chat": chat(chatID)}
}

// api serves /bot<token>/<method>.
func (s *server) api(w http.ResponseWriter, r *http.Request) {
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)
	if len(parts) != 2 || !strings.HasPrefix(parts[0], "bot") {
		http.NotFound(w, r)
		return
	}
	method := parts[1]
	_ = r.ParseMultipartForm(1 << 20)
	field := r.FormValue
	if method == "getUpdates" {
		s.getUpdates(w, r)
		return
	}
	chatID, _ := strconv.ParseInt(field("chat_id"), 10, 64)
	msgID, _ := strconv.Atoi(field("message_id"))

	s.mu.Lock()
	defer s.mu.Unlock()
	e := Entry{Method: method, ChatID: chatID, MessageID: msgID, Text: field("text")}
	if m := field("reply_markup"); m != "" {
		e.Markup = json.RawMessage(m)
	}
	switch method {
	case "getMe":
		reply(w, map[string]any{"id": 999, "is_bot": true, "first_name": "Test home bot", "username": "test_home_bot"})
		return
	case "sendMessage":
		s.nextMsg++
		e.MessageID = s.nextMsg
		reply(w, message(s.nextMsg, chatID, e.Text))
	case "editMessageText", "editMessageReplyMarkup":
		reply(w, message(msgID, chatID, e.Text))
	default:
		e.Fields = map[string]string{}
		for k, v := range r.Form {
			e.Fields[k] = strings.Join(v, ",")
		}
		reply(w, true)
	}
	e.Seq = len(s.log) + 1
	s.log = append(s.log, e)
}

// getUpdates answers with the queued updates from offset on, waiting up to
// the timeout asked (maxPoll at most) for one.
func (s *server) getUpdates(w http.ResponseWriter, r *http.Request) {
	offset, _ := strconv.ParseInt(r.FormValue("offset"), 10, 64)
	timeout, _ := strconv.Atoi(r.FormValue("timeout"))
	wait := min(time.Duration(timeout)*time.Second, maxPoll)
	deadline := time.After(wait)
	for {
		s.mu.Lock()
		kept := s.updates[:0]
		for _, u := range s.updates {
			if u["update_id"].(int64) >= offset {
				kept = append(kept, u)
			}
		}
		s.updates = kept
		if len(s.updates) > 0 {
			out := append([]map[string]any(nil), s.updates...)
			s.mu.Unlock()
			reply(w, out)
			return
		}
		wake := s.wake
		s.mu.Unlock()
		select {
		case <-wake:
		case <-deadline:
			reply(w, []any{})
			return
		case <-r.Context().Done():
			return
		}
	}
}

// queue adds an update; the caller holds s.mu.
func (s *server) queue(u map[string]any) {
	s.nextUpd++
	u["update_id"] = s.nextUpd
	s.updates = append(s.updates, u)
	close(s.wake)
	s.wake = make(chan struct{})
}

func (s *server) control() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /send", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			From int64  `json:"from"`
			Text string `json:"text"`
			Lang string `json:"lang"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.nextMsg++
		id := s.nextMsg
		m := message(id, in.From, in.Text)
		m["from"] = user(in.From, in.Lang)
		if strings.HasPrefix(in.Text, "/") {
			// Telegram marks a command.
			n := len(strings.Fields(in.Text)[0])
			m["entities"] = []any{map[string]any{"type": "bot_command", "offset": 0, "length": n}}
		}
		s.queue(map[string]any{"message": m})
		s.mu.Unlock()
		fmt.Fprintf(w, `{"message_id":%d}`, id)
	})
	mux.HandleFunc("POST /press", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			From      int64  `json:"from"`
			MessageID int    `json:"message_id"`
			Data      string `json:"data"`
			Lang      string `json:"lang"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.queue(map[string]any{"callback_query": map[string]any{
			"id": fmt.Sprintf("cb%d", s.nextUpd+1), "data": in.Data, "chat_instance": "e2e",
			"from": user(in.From, in.Lang), "message": message(in.MessageID, in.From, ""),
		}})
		s.mu.Unlock()
		w.Write([]byte(`{}`))
	})
	mux.HandleFunc("GET /log", func(w http.ResponseWriter, r *http.Request) {
		since, _ := strconv.Atoi(r.URL.Query().Get("since"))
		s.mu.Lock()
		out := []Entry{}
		for _, e := range s.log {
			if e.Seq > since {
				out = append(out, e)
			}
		}
		pending := len(s.updates)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"entries": out, "pending_updates": pending})
	})
	return mux
}

// makeCertificates makes a CA and a certificate of api.telegram.org signed
// by it, and writes the CA to dir/ca.pem (through a rename, so that the
// health check never sees half of it).
func makeCertificates(dir string) (tls.Certificate, error) {
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "faketg test CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(72 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, err
	}
	if ca, err = x509.ParseCertificate(caDER); err != nil {
		return tls.Certificate{}, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "api.telegram.org"},
		DNSNames:  []string{"api.telegram.org"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(72 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return tls.Certificate{}, err
	}
	tmp := filepath.Join(dir, ".ca.pem")
	if err := os.WriteFile(tmp, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o644); err != nil {
		return tls.Certificate{}, err
	}
	if err := os.Rename(tmp, filepath.Join(dir, "ca.pem")); err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: key}, nil
}

func main() {
	cert, err := makeCertificates("/certs")
	if err != nil {
		log.Fatal("faketg: certificates: ", err)
	}
	s := newServer()
	go func() { log.Fatal(http.ListenAndServe(":8080", s.control())) }()
	srv := &http.Server{Addr: ":443", Handler: http.HandlerFunc(s.api), TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}}}
	log.Println("faketg: Bot API on :443, control on :8080")
	log.Fatal(srv.ListenAndServeTLS("", ""))
}

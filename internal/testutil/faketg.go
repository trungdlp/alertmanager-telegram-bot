package testutil

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot/models"
)

// TGCall is one recorded Bot API request.
type TGCall struct {
	Method string
	Params map[string]string
}

// Int returns an integer parameter.
func (c TGCall) Int(name string) int64 {
	v, _ := strconv.ParseInt(c.Params[name], 10, 64)
	return v
}

// Keyboard decodes the reply_markup parameter as an inline keyboard.
func (c TGCall) Keyboard() *models.InlineKeyboardMarkup {
	raw := c.Params["reply_markup"]
	if raw == "" {
		return nil
	}
	var kb models.InlineKeyboardMarkup
	if err := json.Unmarshal([]byte(raw), &kb); err != nil {
		return nil
	}
	return &kb
}

// TGResponse is a scripted error response.
type TGResponse struct {
	Code        int
	Description string
	RetryAfter  int
	MigrateTo   int64
}

// FakeTelegram is a fake Bot API server recording requests.
type FakeTelegram struct {
	Server *httptest.Server
	Token  string

	mu     sync.Mutex
	nextID int
	calls  []TGCall
	script map[string][]TGResponse
}

// NewFakeTelegram starts a fake Bot API.
func NewFakeTelegram() *FakeTelegram {
	f := &FakeTelegram{Token: "123456:TEST-TOKEN", nextID: 100, script: map[string][]TGResponse{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	return f
}

// Close stops the server.
func (f *FakeTelegram) Close() { f.Server.Close() }

// Fail scripts the next responses for a method.
func (f *FakeTelegram) Fail(method string, rs ...TGResponse) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.script[method] = append(f.script[method], rs...)
}

// Calls returns recorded calls for a method ("" for all).
func (f *FakeTelegram) Calls(method string) []TGCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []TGCall
	for _, c := range f.calls {
		if method == "" || c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

// Reset clears recorded calls.
func (f *FakeTelegram) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
}

// WaitFor polls until at least n calls of method are recorded or the timeout passes.
func (f *FakeTelegram) WaitFor(method string, n int, timeout time.Duration) []TGCall {
	deadline := time.Now().Add(timeout)
	for {
		c := f.Calls(method)
		if len(c) >= n || time.Now().After(deadline) {
			return c
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (f *FakeTelegram) serve(w http.ResponseWriter, r *http.Request) {
	prefix := "/bot" + f.Token + "/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		http.NotFound(w, r)
		return
	}
	method := strings.TrimPrefix(r.URL.Path, prefix)
	params := map[string]string{}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		if err := r.ParseMultipartForm(1 << 20); err == nil {
			for k, v := range r.MultipartForm.Value {
				params[k] = v[0]
			}
		}
	}
	f.mu.Lock()
	f.calls = append(f.calls, TGCall{Method: method, Params: params})
	var scripted *TGResponse
	if q := f.script[method]; len(q) > 0 {
		scripted = &q[0]
		f.script[method] = q[1:]
	}
	f.nextID++
	id := f.nextID
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if scripted != nil {
		resp := map[string]any{"ok": false, "error_code": scripted.Code, "description": scripted.Description}
		p := map[string]any{}
		if scripted.RetryAfter > 0 {
			p["retry_after"] = scripted.RetryAfter
		}
		if scripted.MigrateTo != 0 {
			p["migrate_to_chat_id"] = scripted.MigrateTo
		}
		if len(p) > 0 {
			resp["parameters"] = p
		}
		_ = json.NewEncoder(w).Encode(resp)
		return
	}
	var result any
	chatID, _ := strconv.ParseInt(params["chat_id"], 10, 64)
	msgID, _ := strconv.Atoi(params["message_id"])
	switch method {
	case "getMe":
		result = map[string]any{"id": 123456, "is_bot": true, "first_name": "AM", "username": "am_test_bot"}
	case "sendMessage":
		result = message(id, chatID, params["text"])
	case "editMessageText", "editMessageReplyMarkup":
		result = message(msgID, chatID, params["text"])
	case "getUpdates":
		result = []any{}
	default:
		result = true
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
}

func message(id int, chatID int64, text string) map[string]any {
	typ := "private"
	if chatID < 0 {
		typ = "supergroup"
	}
	return map[string]any{"message_id": id, "date": time.Now().Unix(), "text": text,
		"chat": map[string]any{"id": chatID, "type": typ}}
}

// CallbackUpdate builds a callback query update pressing data on a message.
func CallbackUpdate(id string, userID, chatID int64, messageID int, data string) *models.Update {
	raw := fmt.Sprintf(`{"update_id":1,"callback_query":{"id":%q,"from":{"id":%d,"is_bot":false,"first_name":"U%d","username":"user%d"},
		"message":{"message_id":%d,"date":%d,"chat":{"id":%d,"type":"supergroup"}},"chat_instance":"x","data":%q}}`,
		id, userID, userID, userID, messageID, time.Now().Unix(), chatID, data)
	var u models.Update
	if err := json.Unmarshal([]byte(raw), &u); err != nil {
		panic(err)
	}
	return &u
}

// TextUpdate builds a message update.
func TextUpdate(userID, chatID int64, messageID int, text string, replyTo int) *models.Update {
	typ := "supergroup"
	if chatID > 0 {
		typ = "private"
	}
	m := map[string]any{"message_id": messageID, "date": time.Now().Unix(), "text": text,
		"from": map[string]any{"id": userID, "is_bot": false, "first_name": "U", "username": fmt.Sprintf("user%d", userID)},
		"chat": map[string]any{"id": chatID, "type": typ}}
	if replyTo != 0 {
		m["reply_to_message"] = map[string]any{"message_id": replyTo, "date": time.Now().Unix(), "chat": map[string]any{"id": chatID, "type": typ}}
	}
	raw, _ := json.Marshal(map[string]any{"update_id": 2, "message": m})
	var u models.Update
	if err := json.Unmarshal(raw, &u); err != nil {
		panic(err)
	}
	return &u
}

package channel

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/service"
)

func TestChatScopeActualTransport(t *testing.T) {
	c, info, log := traceFixture(t)
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	info.UsingGroup = "carpool-123"
	info.TokenKey = "fixture-sensitive"
	info.TokenId = 1
	service.InitHttpClient()
	client := service.GetHttpClient()
	old := client.Transport
	t.Cleanup(func() { client.Transport = old })
	payload := `{"prompt_cache_key":"my-chat","messages":[{"role":"user","content":"example"}]}`
	var scope string
	client.Transport = traceTransport(func(sent *http.Request) (*http.Response, error) {
		scope = sent.Header.Get(chatScopeHeader)
		body, err := io.ReadAll(sent.Body)
		if len(scope) != 64 || err != nil || string(body) != payload {
			t.Fatal("missing scope or modified body")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: http.NoBody}, nil
	})
	req, err := http.NewRequest(http.MethodPost, "http://codex2api:8080/v1/chat/completions", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := DoRequest(c, req, info)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	for _, s := range []string{scope, info.TokenKey, "my-chat"} {
		if strings.Contains(log.String(), s) {
			t.Fatal("private cache data logged")
		}
	}
}

func TestCodexChatScope(t *testing.T) {
	c, info, _ := traceFixture(t)
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	info.UsingGroup = "cptm-A3"
	info.TokenKey = "fictional-user-key"
	info.TokenId = 1691
	const url = "http://codex2api:8080/v1/chat/completions"
	call := func(dest string) http.Header {
		req := httptest.NewRequest("POST", dest, nil)
		req.Body = &traceUnreadableBody{}
		req.Header.Set(chatScopeHeader, "forged")
		req.Header["x-carpool-chat-scope"] = []string{"also-forged"}
		setCodexChatScope(c, req, info)
		if dest == url && req.Header["x-carpool-chat-scope"] != nil {
			t.Fatal("forged alias survived")
		}
		return req.Header
	}
	first := call(url)
	scope := first.Get(chatScopeHeader)
	if len(scope) != 64 || first.Get("Session-Id") != "" || call(url).Get(chatScopeHeader) != scope || strings.Contains(scope, info.TokenKey) {
		t.Fatal("invalid namespace")
	}
	c.Request.Header.Set("X-Session-Id", "thread")
	session := call(url).Get("Session-Id")
	if session == "" || session == "thread" || session != call(url).Get("Session-Id") {
		t.Fatal("explicit session lost")
	}
	info.TokenId++
	if scope == call(url).Get(chatScopeHeader) || session == call(url).Get("Session-Id") {
		t.Fatal("token isolation lost")
	}
	info.TokenId--
	info.UserId++
	if scope == call(url).Get(chatScopeHeader) {
		t.Fatal("user isolation lost")
	}
	for _, other := range []string{"http://codex2api:8080/v1/responses", "http://codex2api:8080/v1/completions", "https://other.invalid/v1/chat/completions"} {
		if h := call(other); h.Get(chatScopeHeader) != "forged" || h.Get("Session-Id") != "" {
			t.Fatal("unrelated route changed")
		}
	}
	info.UsingGroup = "default"
	if call(url).Get(chatScopeHeader) != "" {
		t.Fatal("unmanaged group gained scope")
	}
}

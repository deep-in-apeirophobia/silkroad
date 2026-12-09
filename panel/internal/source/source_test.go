package source

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGatewayToken(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.Header.Get("Authorization"))
		w.Write([]byte(`{"services":[{"name":"a"}]}`))
	}))
	defer srv.Close()
	tf := filepath.Join(t.TempDir(), "token")
	g := &Gateway{BaseURL: srv.URL, TokenFile: tf, Client: srv.Client()}
	if _, err := g.Services(t.Context()); err == nil {
		t.Error("missing token file accepted")
	}
	for _, bad := range []string{"", "  \n", "two words"} {
		os.WriteFile(tf, []byte(bad), 0o600)
		if _, err := g.Services(t.Context()); err == nil {
			t.Errorf("token %q accepted", bad)
		}
	}
	// Re-read on every call: the kubelet rotates the projected token.
	os.WriteFile(tf, []byte("one\n"), 0o600)
	g.Services(t.Context())
	os.WriteFile(tf, []byte("two"), 0o600)
	g.Services(t.Context())
	if len(got) != 2 || got[0] != "GET Bearer one" || got[1] != "GET Bearer two" {
		t.Errorf("requests %v", got)
	}
}

func TestGatewayErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/services":
			w.WriteHeader(403)
			w.Write([]byte(`{"error":{"code":"forbidden","message":"not a viewer\nsecond line"}}`))
		case "/v1/pages":
			w.Write([]byte("not json"))
		case "/v1/identities":
			w.Write([]byte(`{"identities":[` + strings.Repeat(`{"name":"x"},`, 400000) + `{}]}`))
		case "/v1/grants":
			w.WriteHeader(500)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	tf := filepath.Join(t.TempDir(), "token")
	os.WriteFile(tf, []byte("t"), 0o600)
	g := &Gateway{BaseURL: srv.URL, TokenFile: tf, Client: srv.Client()}
	if _, err := g.Services(t.Context()); err == nil || err.Error() != "gateway: HTTP 403: forbidden: not a viewer" {
		t.Errorf("403: %v", err)
	}
	if _, err := g.Pages(t.Context()); err == nil || !strings.Contains(err.Error(), "invalid JSON") {
		t.Errorf("bad JSON: %v", err)
	}
	if _, err := g.Identities(t.Context()); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("huge: %v", err)
	}
	if _, err := g.Grants(t.Context()); err == nil || err.Error() != "gateway: HTTP 500" {
		t.Errorf("500: %v", err)
	}
	if _, err := g.Messages(t.Context(), 5); !errors.Is(err, ErrNotFound) {
		t.Errorf("404: %v", err)
	}
}

func TestMetricsQuery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("query") {
		case "vec":
			w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[
				{"metric":{"pod":"a"},"value":[1,"1.5"]},{"metric":{"pod":"b"},"value":[1,"NaN"]},{"metric":{"pod":"c"},"value":[1,7]}]}}`))
		case "scalar":
			w.Write([]byte(`{"status":"success","data":{"resultType":"scalar","result":[1,"3"]}}`))
		case "bad":
			w.WriteHeader(422)
			w.Write([]byte(`{"status":"error","error":"parse error"}`))
		default:
			w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))
		}
	}))
	defer srv.Close()
	m := &Metrics{BaseURL: srv.URL, Client: srv.Client()}
	v, err := m.Query(t.Context(), "vec")
	if err != nil || len(v) != 1 || v[0].Labels["pod"] != "a" || v[0].Value != 1.5 {
		t.Errorf("vector: %v %v", v, err)
	}
	if v, err := m.Query(t.Context(), "scalar"); err != nil || len(v) != 1 || v[0].Value != 3 {
		t.Errorf("scalar: %v %v", v, err)
	}
	if _, err := m.Query(t.Context(), "bad"); err == nil || err.Error() != "metrics store: HTTP 422: parse error" {
		t.Errorf("error: %v", err)
	}
	if _, err := m.Query(t.Context(), "matrix"); err == nil {
		t.Error("matrix accepted")
	}
}

func TestLogsQuery(t *testing.T) {
	var form string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		form = r.PostForm.Encode()
		w.Write([]byte(`{"_time":"2026-12-08T11:00:02Z","_msg":"c","pod":"p"}
{"_time":"2026-12-08T11:00:01Z","_msg":"b","pod":"p","container":"x"}

{"_time":"2026-12-08T11:00:00Z","_msg":"a"}
`))
	}))
	defer srv.Close()
	l := &Logs{BaseURL: srv.URL, Client: srv.Client()}
	lines, err := l.Query(t.Context(), "q", 2)
	if err != nil || len(lines) != 2 || lines[0].Msg != "b" || lines[1].Msg != "c" || lines[0].Container != "x" {
		t.Errorf("%+v %v", lines, err)
	}
	if form != "limit=2&query=q" {
		t.Errorf("form %q", form)
	}
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Loyalsoldier/cn-blocked-domain/internal/greatfire"
)

type pageTransport struct{}

func (pageTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"total":1,"items":[{"url":"https://example.org"}]}`)),
	}, nil
}

type fatalMessage string

func (message fatalMessage) Write(data []byte) (int, error) {
	if strings.Contains(string(data), string(message)) {
		panic(message)
	}
	return len(data), nil
}

func TestCLI(t *testing.T) {
	oldArgs, oldFlags := os.Args, flag.CommandLine
	oldTransport, oldWriter := http.DefaultTransport, log.Writer()
	t.Cleanup(func() {
		os.Args, flag.CommandLine = oldArgs, oldFlags
		http.DefaultTransport = oldTransport
		log.SetOutput(oldWriter)
	})
	http.DefaultTransport = pageTransport{}
	dir := t.TempDir()
	os.Args = []string{"cn-blocked-domain", "-outdir", dir, "-pages", "1"}
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ContinueOnError)
	main()
	output := filepath.Join(dir, domainsFile)
	if got, err := os.ReadFile(output); err != nil || string(got) != "example.org\n" {
		t.Fatalf("got %q, %v; want example.org", got, err)
	}
	for _, test := range []struct {
		option, value string
		want          fatalMessage
	}{
		{"-parallel", "0", "-parallel must be at least 1"},
		{"-pages", "-1", "-pages must not be negative"},
		{"-outdir", output, fatalMessage(output)},
	} {
		t.Run(test.option, func(t *testing.T) {
			os.Args = []string{"cn-blocked-domain", test.option, test.value}
			flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ContinueOnError)
			log.SetOutput(test.want)
			defer log.SetOutput(oldWriter)
			defer func() {
				if got := recover(); got != test.want {
					t.Fatalf("got %v; want fatal message containing %q", got, test.want)
				}
			}()
			main()
		})
	}
}

func TestRun(t *testing.T) {
	entries := []string{
		"WWW.Google.COM", "google.com", "google.com", "bu\u0308cher.de", "İ.com",
		"1.1.1.0", "1.1.1.1", "[::ffff:1.1.1.2]", "1.1.1.3", "1.1.1.5",
		"[2001:db8::]", "[2001:db8::1]", "not_a_domain", "not_a_domain", "bad..domain",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := greatfire.Page{Total: len(entries)}
		for _, entry := range entries {
			p.Items = append(p.Items, greatfire.Item{URL: "https://" + entry + "/path"})
		}
		json.NewEncoder(w).Encode(p)
	}))
	defer srv.Close()
	client := greatfire.NewClient(2)
	client.BaseURL = srv.URL
	outDir := filepath.Join(t.TempDir(), "publish")
	if err := run(context.Background(), client, outDir); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		domainsFile:      "google.com\nxn--bcher-kva.de\nxn--i-9bb.com\n",
		deduplicatedFile: "www.google.com\n",
		ipFile:           "1.1.1.0/30\n1.1.1.5/32\n2001:db8::/127\n",
		invalidFile:      "bad..domain\nnot_a_domain\n",
	} {
		got, err := os.ReadFile(filepath.Join(outDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("%s = %q; want %q", name, got, want)
		}
	}
}

func TestRunOutputErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprint(w, `{"total":0,"items":[]}`)
	}))
	defer srv.Close()
	client := greatfire.NewClient(1)
	client.BaseURL = srv.URL
	dir := t.TempDir()
	file := filepath.Join(dir, domainsFile)
	if err := os.Mkdir(file, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), client, dir); err == nil {
		t.Fatal("expected file creation to fail for an existing directory")
	}
	if err := os.WriteFile(filepath.Join(dir, "blocked"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), client, filepath.Join(dir, "blocked")); err == nil {
		t.Fatal("expected directory creation to fail for an existing file")
	}
}

func TestWriteAndCloseError(t *testing.T) {
	file, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	file.Close()
	if err := writeAndClose(file, []string{"example.com"}); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("got %v; want a closed file error", err)
	}
}

func TestRunFetchErrorPreservesFiles(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") == "0" {
			json.NewEncoder(w).Encode(greatfire.Page{
				Total: greatfire.PageSize + 1,
				Items: make([]greatfire.Item, greatfire.PageSize),
			})
			return
		}
		fmt.Fprint(w, `{"error":"temporarily unavailable"}`)
	}))
	defer srv.Close()
	client := greatfire.NewClient(2)
	client.BaseURL = srv.URL
	client.Retries = 0
	outDir := t.TempDir()
	names := []string{domainsFile, deduplicatedFile, ipFile, invalidFile}
	const contents = "previous output\n"
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(outDir, name), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := run(context.Background(), client, outDir); err == nil {
		t.Fatal("expected fetch error")
	}
	for _, name := range names {
		got, err := os.ReadFile(filepath.Join(outDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != contents {
			t.Errorf("%s was overwritten: %q", name, got)
		}
	}
}

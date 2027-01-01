// Command make builds the web page a phone reaches a Factor through: the client as
// WebAssembly and the files in ../web, each named after what is in it. The same
// version gives the same bytes on any machine, so anybody can check a page that is
// being served against this repository.
package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"flag"
	"fmt"
	"go/version"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

func main() {
	out := flag.String("out", "dist/page", "where the page goes")
	rendezvous := flag.String("rendezvous", "", "the rendezvous it connects through, like wss://rendezvous.example.com; empty for the one that serves it")
	flag.Parse()
	if err := build(*out, *rendezvous); err != nil {
		fmt.Fprintln(os.Stderr, "page:", err)
		os.Exit(1)
	}
}

func build(out, rendezvous string) error {
	module, err := run(nil, "go", "list", "-m", "-f", "{{.Dir}} go{{.GoVersion}}", "github.com/cyqlelabs/factor")
	if err != nil {
		return err
	}
	dir, release, _ := strings.Cut(strings.TrimSpace(string(module)), " go")
	// Another release of Go compiles to other bytes, and its glue fits only itself.
	env := append(os.Environ(), "GOTOOLCHAIN=go"+release, "GOOS=js", "GOARCH=wasm", "CGO_ENABLED=0", "GOFLAGS=", "GOWASM=", "GOEXPERIMENT=", "GOFIPS140=off")
	if version.Compare(runtime.Version(), "go"+release) < 0 {
		return fmt.Errorf("building the page takes Go %s", release)
	}
	tmp, err := os.MkdirTemp("", "factor-page-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	wasm := filepath.Join(tmp, "client.wasm")
	if _, err := run(env, "go", "build", "-trimpath", "-buildvcs=false", "-ldflags", "-s -w -buildid=", "-o", wasm,
		"github.com/cyqlelabs/factor/internal/connections/page/client"); err != nil {
		return err
	}
	goroot, err := run(env, "go", "env", "GOROOT")
	if err != nil {
		return err
	}

	policy := "default-src 'none'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self'; font-src 'self'; img-src 'self'; " +
		"connect-src 'self'" + reach(rendezvous) + "; base-uri 'none'; form-action 'none'; require-trusted-types-for 'script'; trusted-types 'none'"
	b := builder{out: out, fill: []string{"{{rendezvous}}", rendezvous, "{{policy}}", policy}}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	web := filepath.Join(dir, "internal/connections/page/web")
	b.add("client.wasm", wasm)
	b.add("mark.svg", filepath.Join(dir, "site/assets/mark.svg"))
	b.add("atkinson.woff2", filepath.Join(dir, "site/fonts/atkinson.woff2"))
	b.add("atkinson-license.txt", filepath.Join(dir, "site/fonts/LICENSE-atkinson.txt"))
	b.add("page.css", filepath.Join(web, "page.css"))
	b.add("page.js", filepath.Join(strings.TrimSpace(string(goroot)), "lib/wasm/wasm_exec.js"),
		filepath.Join(web, "link.js"), filepath.Join(web, "keep.js"), filepath.Join(web, "page.js"))
	b.add("index.html", filepath.Join(web, "index.html"))
	return b.err
}

// reach is the addresses of the rendezvous for the page's policy: its sockets, and
// the plain request that goes before the first.
func reach(rendezvous string) string {
	u, err := url.Parse(rendezvous)
	if rendezvous == "" || err != nil {
		return ""
	}
	return fmt.Sprintf(" %s://%s %s://%s", u.Scheme, u.Host, strings.Replace(u.Scheme, "ws", "http", 1), u.Host)
}

func run(env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	cmd.Env = env
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", name, args[0], err)
	}
	return out, nil
}

// builder writes the files of a page. What one is called, and what its bytes have to
// hash to, goes into those that come after it.
type builder struct {
	out  string
	fill []string
	err  error
}

func (b *builder) add(name string, from ...string) {
	if b.err != nil {
		return
	}
	var data []byte
	for _, file := range from {
		part, err := os.ReadFile(file)
		if err != nil {
			b.err = err
			return
		}
		data = append(append(data, part...), '\n')
	}
	if len(from) == 1 {
		data = data[:len(data)-1]
	}
	ext := filepath.Ext(name)
	text := ext == ".html" || ext == ".css" || ext == ".js"
	if text {
		data = []byte(strings.NewReplacer(b.fill...).Replace(string(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")))))
	}
	sum := sha512.Sum384(data)
	served := name
	if ext != ".html" && ext != ".txt" {
		served = strings.TrimSuffix(name, ext) + "-" + hex.EncodeToString(sum[:6]) + ext
	}
	b.fill = append(b.fill, "{{"+name+"}}", served, "{{"+name+" integrity}}", "sha384-"+base64.StdEncoding.EncodeToString(sum[:]))
	if b.err = os.WriteFile(filepath.Join(b.out, served), data, 0o644); b.err != nil || !text && ext != ".wasm" {
		return
	}
	var zipped bytes.Buffer
	z, _ := gzip.NewWriterLevel(&zipped, gzip.BestCompression)
	_, _ = z.Write(data)
	_ = z.Close()
	b.err = os.WriteFile(filepath.Join(b.out, served+".gz"), zipped.Bytes(), 0o644)
}

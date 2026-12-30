//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/stek0v/levara/pkg/embcontract"
	"github.com/stek0v/levara/pkg/embed"
)

var contract = embcontract.Contract{Encoder: embed.GemmaModel, Dim: embed.GemmaDimensions, Pooling: "mean", Normalization: "l2", Metric: "cosine"}

const pinnedGGUF = "6f1bd4ac6c5df7444f9cca7ca36cafe6cfa34cd6f49fefb1e0b4be8143aed8bc"
const documentPrompt = "title: none | text: "
const provenanceKey = "archive_chunk"

type parent struct {
	id, field, text string
	meta            map[string]json.RawMessage
}

func parseParent(id string, data []byte) (parent, error) {
	p := parent{id: id}
	if !utf8.Valid(data) {
		return p, errors.New("source metadata is not valid UTF-8")
	}
	if err := json.Unmarshal(data, &p.meta); err != nil {
		return p, err
	}
	if _, exists := p.meta[provenanceKey]; exists {
		return p, errors.New("source metadata already uses reserved archive_chunk field")
	}
	for _, key := range []string{"text", "description", "name", "content"} {
		if raw, ok := p.meta[key]; ok && string(raw) != "null" {
			var text string
			if err := json.Unmarshal(raw, &text); err != nil {
				return p, fmt.Errorf("non-string archive field %s", key)
			}
			if text != "" {
				p.field = key
				p.text = text
				return p, nil
			}
		}
	}
	return p, errors.New("archive metadata has no supported nonempty text field")
}

type link struct {
	Parent string `json:"parent_id"`
	Field  string `json:"field"`
	Part   int    `json:"part"`
	Parts  int    `json:"parts"`
	Start  int    `json:"start_byte"`
	End    int    `json:"end_byte"`
}

func (p parent) metadata(l link) ([]byte, error) {
	// Preserve arbitrary JSON numbers, ACLs and original cross-record identifiers.
	// The selected text field is the exact byte slice represented by the vector.
	m := make(map[string]json.RawMessage, len(p.meta)+3)
	for k, v := range p.meta {
		m[k] = v
	}
	m[p.field], _ = json.Marshal(p.text[l.Start:l.End])
	m[provenanceKey], _ = json.Marshal(l)
	m[embcontract.MetadataContractKey], _ = json.Marshal(contract)
	m[embcontract.MetadataVersionKey], _ = json.Marshal(contract.Fingerprint())
	return json.Marshal(m)
}

type provider struct {
	url    string
	client *http.Client
}

func localProvider(raw string) (*provider, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || !net.ParseIP(u.Hostname()).IsLoopback() || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("llama must be an HTTP loopback IP origin")
	}
	return &provider{strings.TrimRight(raw, "/"), &http.Client{Timeout: 2 * time.Minute, Transport: &http.Transport{MaxIdleConnsPerHost: 2}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// Cross-restart reuse requires an operator-selected weights file and a matching
// local llama process. Never open a path supplied by the HTTP service.
func (p *provider) reuseScope(ctx context.Context, gguf, expected string, tokens int) ([sha256.Size]byte, error) {
	var session [sha256.Size]byte
	if _, err := rand.Read(session[:]); err != nil {
		return session, err
	}
	base := cacheScope(tokens)
	if gguf == "" {
		return cacheDigest(base, session[:]), nil
	}
	path, err := filepath.Abs(gguf)
	if err != nil {
		return session, err
	}
	f, err := os.Open(path)
	if err != nil {
		return session, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return session, errors.New("expected a regular local GGUF file")
	}
	digest, err := fileDigest(f, st.Size())
	if err != nil || digest != expected {
		return session, fmt.Errorf("local GGUF SHA256 mismatch, expected %s", expected)
	}
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(probe, http.MethodGet, p.url+"/props", nil)
	if err != nil {
		return session, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return cacheDigest(base, session[:]), ctx.Err()
	}
	defer resp.Body.Close()
	var props struct {
		Alias string `json:"model_alias"`
		Path  string `json:"model_path"`
		Build string `json:"build_info"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&props) != nil ||
		props.Alias == "" || props.Path == "" || props.Build == "" {
		return cacheDigest(base, session[:]), nil
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return session, err
	}
	if props.Alias != contract.Encoder || (props.Path != path && props.Path != resolved) {
		return session, errors.New("llama /props does not match the selected GGUF or model name")
	}
	return cacheDigest(base, []byte(digest+"\x00"+props.Build)), nil
}

func (p *provider) post(ctx context.Context, path string, payload, out any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", p.url+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	r, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return fmt.Errorf("%s returned HTTP %d", path, r.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(r.Body, 32<<20)).Decode(out)
}
func (p *provider) count(ctx context.Context, text string) (int, error) {
	var response struct {
		Tokens []int `json:"tokens"`
	}
	err := p.post(ctx, "/tokenize", map[string]any{"content": documentPrompt + text, "add_special": true, "parse_special": true}, &response)
	if err == nil && len(response.Tokens) == 0 {
		err = errors.New("empty tokenization response")
	}
	return len(response.Tokens), err
}

type piece struct{ start, end, tokens int }

func (p *provider) split(ctx context.Context, text string, limit int) ([]piece, error) {
	var pieces []piece
	var visit func(int, int) error
	visit = func(a, b int) error {
		chunk := text[a:b]
		// Bound requests to the tokenizer even if one archive entry is a megabyte.
		if len(chunk) <= 16*limit {
			n, err := p.count(ctx, chunk)
			if err != nil {
				return err
			}
			if n <= limit {
				pieces = append(pieces, piece{a, b, n})
				return nil
			}
		}
		mid := len(chunk) / 2
		// Prefer a nearby natural boundary, preserving every separator byte.
		for i := mid; i > mid/2; i-- {
			if chunk[i-1] == '\n' || chunk[i-1] == ' ' {
				mid = i
				break
			}
		}
		for mid > 0 && !utf8.RuneStart(chunk[mid]) {
			mid--
		}
		if mid == 0 {
			_, mid = utf8.DecodeRuneInString(chunk)
		}
		if mid <= 0 || mid >= len(chunk) {
			return errors.New("single character plus document prompt exceeds token limit")
		}
		if err := visit(a, a+mid); err != nil {
			return err
		}
		return visit(a+mid, b)
	}
	err := visit(0, len(text))
	return pieces, err
}

type output struct {
	id, text string
	meta     []byte
	tokens   int
}

func (p *provider) vectors(ctx context.Context, items []output) ([][]float32, error) {
	input := make([]string, len(items))
	tokens := 0
	for i, v := range items {
		input[i] = documentPrompt + v.text
		tokens += v.tokens
	}
	var r struct {
		Model string `json:"model"`
		Data  []struct {
			Index  *int      `json:"index"`
			Vector []float32 `json:"embedding"`
		} `json:"data"`
		Usage struct {
			Prompt int `json:"prompt_tokens"`
		} `json:"usage"`
	}
	if err := p.post(ctx, "/v1/embeddings", map[string]any{"input": input, "model": embed.GemmaModel}, &r); err != nil {
		return nil, err
	}
	if r.Model != embed.GemmaModel || len(r.Data) != len(items) || r.Usage.Prompt != tokens {
		return nil, fmt.Errorf("embedding contract mismatch: model=%q count=%d/%d prompt_tokens=%d/%d", r.Model, len(r.Data), len(items), r.Usage.Prompt, tokens)
	}
	for _, d := range r.Data {
		if d.Index == nil {
			return nil, errors.New("missing embedding index")
		}
	}
	sort.Slice(r.Data, func(i, j int) bool { return *r.Data[i].Index < *r.Data[j].Index })
	vecs := make([][]float32, len(r.Data))
	for i, d := range r.Data {
		if *d.Index != i || len(d.Vector) != contract.Dim {
			return nil, errors.New("invalid embedding index or dimensions")
		}
		var norm float64
		for _, v := range d.Vector {
			norm += float64(v) * float64(v)
		}
		if math.IsNaN(norm) || math.Abs(norm-1) > .015 {
			return nil, fmt.Errorf("embedding %d is not unit normalized", i)
		}
		vecs[i] = d.Vector
	}
	return vecs, nil
}

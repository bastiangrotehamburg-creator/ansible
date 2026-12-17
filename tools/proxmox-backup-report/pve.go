package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// obj ist ein JSON-Objekt der Proxmox-API. Proxmox liefert Zahlen mal als Zahl,
// mal als String – die Zugriffsfunktionen gleichen das aus.
type obj map[string]any

func (o obj) str(key string) string {
	switch v := o[key].(type) {
	case nil:
		return ""
	case string:
		return v
	case json.Number:
		return v.String()
	case bool:
		if v {
			return "1"
		}
		return "0"
	default:
		return fmt.Sprint(v)
	}
}

func (o obj) num(key string) int64 {
	n, _ := strconv.ParseFloat(o.str(key), 64)
	return int64(n)
}

func (o obj) has(key string) bool {
	v, ok := o[key]
	return ok && v != nil && o.str(key) != ""
}

func (o obj) sub(key string) obj {
	if m, ok := o[key].(map[string]any); ok {
		return obj(m)
	}
	return obj{}
}

// Client spricht die Proxmox-VE-API mit einem API-Token an (nur GET).
type Client struct {
	base string
	auth string
	http *http.Client
}

func newClient(cl ClusterConfig, timeout time.Duration) (*Client, error) {
	tlsCfg := &tls.Config{InsecureSkipVerify: !boolDefault(cl.ValidateCerts, true)} //nolint:gosec // bewusst konfigurierbar
	if cl.CAFile != "" {
		pem, err := os.ReadFile(cl.CAFile)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s: kein gültiges Zertifikat", cl.CAFile)
		}
		tlsCfg.RootCAs = pool
	}
	base := strings.TrimRight(cl.APIURL, "/")
	if !strings.HasSuffix(base, "/api2/json") {
		base += "/api2/json"
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = tlsCfg
	return &Client{
		base: base,
		auth: fmt.Sprintf("PVEAPIToken=%s=%s", cl.APITokenID, cl.APITokenSecret),
		http: &http.Client{Timeout: timeout, Transport: transport},
	}, nil
}

// list ruft einen Endpunkt auf, dessen "data" eine Liste von Objekten ist.
func (c *Client) list(ctx context.Context, path string, query url.Values) ([]obj, error) {
	u := c.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", c.auth)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = resp.Status
		}
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
	}
	var envelope struct {
		Data []map[string]any `json:"data"`
	}
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber()
	if err := dec.Decode(&envelope); err != nil {
		return nil, fmt.Errorf("%s: ungültige Antwort: %w", path, err)
	}
	out := make([]obj, len(envelope.Data))
	for i, m := range envelope.Data {
		out[i] = obj(m)
	}
	return out, nil
}

func seg(s string) string { return url.PathEscape(s) }

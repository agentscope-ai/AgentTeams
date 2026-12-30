package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const WorkerAPIPort = 18961
const WorkerAPIPath = "/v1/chat/completions"

type WorkerAPI struct {
	PendingKey bool     `json:"pendingKey,omitempty"`
	Domain     string   `json:"domain"`
	Revision   string   `json:"revision"`
	Enabled    bool     `json:"enabled"`
	Keys       []string `json:"keys"`
	APIKey     string   `json:"apiKey,omitempty"`
}

var ErrAPIConflict = errors.New("worker API changed")
var apiID = regexp.MustCompile("^[a-f0-9]{24}$")

func apiPrefix(name string) string {
	hash := sha256.Sum256([]byte(name))
	return "wi-" + hex.EncodeToString(hash[:8])
}

func (c *HigressClient) WorkerAPIStatus(ctx context.Context, name, domain string) (WorkerAPI, error) {
	state := WorkerAPI{Domain: domain, Keys: []string{}}
	prefix := apiPrefix(name)
	data, status, err := c.doJSON(ctx, http.MethodGet, "/v1/routes/"+prefix, nil)
	if err != nil {
		return state, err
	}
	if status == 404 {
		return state, nil
	}
	var route struct {
		Data struct {
			Version    string
			Domains    []string
			AuthConfig struct {
				Enabled          bool
				AllowedConsumers []string
			}
		}
	}
	if status != 200 || json.Unmarshal(data, &route) != nil || len(route.Data.Domains) != 1 || route.Data.Domains[0] != domain || !route.Data.AuthConfig.Enabled || route.Data.Version == "" {
		return state, errors.New("unexpected worker route")
	}
	for _, key := range route.Data.AuthConfig.AllowedConsumers {
		id, ok := strings.CutPrefix(key, prefix+"-")
		if !ok || !apiID.MatchString(id) {
			return state, errors.New("unexpected consumer")
		}
		state.Keys = append(state.Keys, id)
	}
	if len(state.Keys) < 1 || len(state.Keys) > 2 {
		return state, errors.New("invalid consumer count")
	}
	sort.Sort(sort.Reverse(sort.StringSlice(state.Keys)))
	// Zero timestamp denotes an unissued placeholder. Its secret is never returned.
	state.PendingKey = len(state.Keys) == 1 && strings.HasPrefix(state.Keys[0], "000000000000")
	state.Enabled = true
	state.Revision = route.Data.Version
	return state, nil
}

// PublishWorkerAPI changes only the gateway. Keys are write-only. During a
// rotation the operator migrates clients before retiring the older consumer.
func (c *HigressClient) PublishWorkerAPI(ctx context.Context, name, domain, ip, action, revision string) (WorkerAPI, error) {
	state, err := c.WorkerAPIStatus(ctx, name, domain)
	if err != nil {
		return WorkerAPI{}, err
	}
	if revision != state.Revision {
		return WorkerAPI{}, ErrAPIConflict
	}
	prefix := apiPrefix(name)
	old := state.Keys
	keys := append([]string{}, old...)
	var raw, added string
	switch action {
	case "disable":
		if err = c.DeleteRoute(ctx, prefix); err != nil {
			return WorkerAPI{}, err
		}
		for _, id := range old {
			if e := c.DeleteConsumer(ctx, prefix+"-"+id); e != nil {
				err = e
			}
		}
		c.deleteServiceSource(ctx, prefix)
		// Preserve operator-managed domains and TLS settings.
		return WorkerAPI{Domain: domain, Keys: []string{}}, err
	case "enable", "provision", "rotate", "replace":
		creating := action == "enable" || action == "provision"
		if creating == state.Enabled || action == "rotate" && (len(keys) != 1 || state.PendingKey) {
			return WorkerAPI{}, ErrAPIConflict
		}
		if action == "replace" {
			keys = nil
		}
		var material [32]byte
		rand.Read(material[:])
		raw = "atw_" + hex.EncodeToString(material[:])
		var nonce [6]byte
		rand.Read(nonce[:])
		stamp := time.Now().UnixMilli()
		if action == "provision" {
			stamp = 0
		}
		if len(old) > 0 {
			last, _ := strconv.ParseInt(old[0][:12], 16, 64)
			stamp = max(stamp, last+1)
		}
		added = fmt.Sprintf("%012x%x", stamp, nonce)
		keys = append([]string{added}, keys...)
	case "retire":
		if len(keys) != 2 {
			return WorkerAPI{}, ErrAPIConflict
		}
		keys = keys[:1]
	case "refresh":
		if !state.Enabled {
			return WorkerAPI{}, ErrAPIConflict
		}
	default:
		return WorkerAPI{}, errors.New("unknown action")
	}
	if net.ParseIP(ip).To4() == nil {
		return WorkerAPI{}, errors.New("no upstream")
	}
	if err = c.ensureDomain(ctx, domain); err != nil {
		return WorkerAPI{}, err
	}
	if err = c.ensureStaticServiceSource(ctx, prefix, ip, WorkerAPIPort, "http"); err != nil {
		return WorkerAPI{}, err
	}
	if added != "" {
		res, e := c.EnsureConsumer(ctx, ConsumerRequest{Name: prefix + "-" + added, CredentialKey: raw})
		if e != nil || res.Status != "created" {
			return WorkerAPI{}, errors.New("cannot create invocation consumer")
		}
	}
	consumers := make([]string, len(keys))
	for i, id := range keys {
		consumers[i] = prefix + "-" + id
	}
	route := routeBody(prefix, []string{domain}, prefix+".static", WorkerAPIPort, WorkerAPIPath)
	route["path"].(map[string]interface{})["matchType"] = "EQUAL"
	route["methods"] = []string{"POST"}
	route["authConfig"] = map[string]any{"enabled": true, "allowedCredentialTypes": []string{"key-auth"}, "allowedConsumers": consumers}
	method, path := http.MethodPost, "/v1/routes"
	if state.Enabled {
		method, path = http.MethodPut, path+"/"+prefix
		route["version"] = revision
	}
	_, status, e := c.doJSON(ctx, method, path, route)
	if e != nil || status < 200 || status >= 300 {
		if added != "" {
			_ = c.DeleteConsumer(context.WithoutCancel(ctx), prefix+"-"+added)
		}
		return WorkerAPI{}, errors.New("cannot save invocation route")
	}
	for _, id := range old {
		retained := false
		for _, current := range keys {
			if current == id {
				retained = true
			}
		}
		if !retained {
			if e = c.DeleteConsumer(ctx, prefix+"-"+id); e != nil {
				return WorkerAPI{}, e
			}
		}
	}
	result, err := c.WorkerAPIStatus(ctx, name, domain)
	if err != nil || strings.Join(result.Keys, ",") != strings.Join(keys, ",") {
		return WorkerAPI{}, ErrAPIConflict
	}
	if action != "provision" {
		result.APIKey = raw
	}
	return result, nil
}

var invocationConsumer = regexp.MustCompile("^wi-[0-9a-f]{16}-[0-9a-f]{24}$")

func IsInvocationConsumer(name string) bool { return invocationConsumer.MatchString(name) }

func WorkerListener(ctx context.Context, host, name string) (string, error) {
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
	if err != nil || len(ips) != 1 || !ips[0].IsPrivate() {
		return "", errors.New("no private worker IP")
	}
	ip := ips[0].String()
	request, err := http.NewRequestWithContext(ctx, "GET", "http://"+ip+":18961/_agentteams/ready", nil)
	if err != nil {
		return "", err
	}
	hc := http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := hc.Do(request)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var ready struct {
		Worker  string
		Version int
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 1024)).Decode(&ready) != nil || ready.Version != 1 || ready.Worker != name {
		return "", errors.New("worker API identity mismatch")
	}
	return ip, nil
}

// Refresh only the existing source when Docker assigns a different IP.
func (c *HigressClient) RefreshWorkerAPI(ctx context.Context, host, name string) error {
	ip, err := WorkerListener(ctx, host, name)
	if err != nil {
		return err
	}
	prefix := apiPrefix(name)
	path := "/v1/service-sources/" + prefix
	body, code, err := c.doJSON(ctx, http.MethodGet, path, nil)
	var result struct{ Data map[string]any }
	if err != nil || code != 200 || json.Unmarshal(body, &result) != nil || result.Data["type"] != "static" {
		return errors.New("missing worker source")
	}
	address := net.JoinHostPort(ip, strconv.Itoa(WorkerAPIPort))
	if result.Data["domain"] == address {
		return nil
	}
	result.Data["domain"] = address
	_, code, err = c.doJSON(ctx, http.MethodPut, path, result.Data)
	if err != nil || code < 200 || code >= 300 {
		return errors.New("worker source update failed")
	}
	return nil
}

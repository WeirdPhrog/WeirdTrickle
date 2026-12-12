//go:build entware_kn

package interfaces

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	keeneticRCIBaseURL = "http://127.0.0.1:79"
	keeneticRCITimeout = 2 * time.Second
)

type KeeneticRouterSpecificAPI struct {
	baseURL   string
	client    *http.Client
	tokenPath string
	legacy    func() bool

	mu         sync.Mutex
	rejected   [sha256.Size]byte
	retryAfter time.Time
}

type keeneticInterfaceMeta struct {
	Description   string `json:"description"`
	InterfaceName string `json:"interface-name"`
}

type keeneticInterfaceSystemNameRequest struct {
	Show struct {
		Interface struct {
			Name       string `json:"name"`
			Details    string `json:"details"`
			SystemName string `json:"system-name"`
		} `json:"interface"`
	} `json:"show"`
}

type keeneticInterfaceSystemNameResponse struct {
	Show struct {
		Interface struct {
			SystemName string `json:"system-name"`
		} `json:"interface"`
	} `json:"show"`
}

func NewKeeneticRouterSpecificAPI() *KeeneticRouterSpecificAPI {
	return &KeeneticRouterSpecificAPI{
		baseURL: keeneticRCIBaseURL,
		client: &http.Client{
			Timeout: keeneticRCITimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		tokenPath: "/opt/etc/weirdtrickle/rci-token",
		legacy:    cachedLegacyFirmware(legacyKeeneticFirmware),
	}
}

func (a *KeeneticRouterSpecificAPI) GetIfaceAliases() (map[string]string, error) {
	// Serialize the two requests so concurrent WebUI loads cannot retry a
	// rejected token before the first rejection has been recorded.
	a.mu.Lock()
	defer a.mu.Unlock()
	token, err := a.rciToken()
	if err != nil {
		return nil, err
	}
	if time.Now().Before(a.retryAfter) && a.rejected == sha256.Sum256([]byte(token)) {
		return nil, fmt.Errorf("RCI access temporarily suspended after authorization failure")
	}

	interfaces, err := a.interfaceList(token)
	if err != nil {
		return nil, err
	}

	interfaceIDs := make([]string, 0, len(interfaces))
	for interfaceID := range interfaces {
		interfaceIDs = append(interfaceIDs, interfaceID)
	}
	sort.Strings(interfaceIDs) // map order would make the choice between duplicate system names random

	systemNames, err := a.interfaceSystemNames(token, interfaceIDs)
	if err != nil {
		return nil, err
	}

	aliases := make(map[string]string, len(systemNames))
	fromDescription := make(map[string]bool, len(systemNames))
	for _, interfaceID := range interfaceIDs {
		systemName := systemNames[interfaceID]
		if systemName == "" {
			continue
		}

		meta := interfaces[interfaceID]
		alias := strings.TrimSpace(meta.Description)
		described := alias != ""
		if !described {
			alias = strings.TrimSpace(meta.InterfaceName)
		}
		if alias == "" || alias == systemName {
			continue
		}

		// Several Keenetic interfaces can share one system name (Port "0" is the
		// same eth3 as GigabitEthernet1); a description beats a bare port label.
		if _, taken := aliases[systemName]; taken && (fromDescription[systemName] || !described) {
			continue
		}
		aliases[systemName] = alias
		fromDescription[systemName] = described
	}

	return aliases, nil
}

func (a *KeeneticRouterSpecificAPI) request(method, path, token string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(method, a.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("X-NDMA-TKN", token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("local RCI request failed")
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			a.rejected = sha256.Sum256([]byte(token))
			a.retryAfter = time.Now().Add(15 * time.Minute)
		}
		return nil, fmt.Errorf("local RCI returned HTTP %d", resp.StatusCode)
	}
	return resp, nil
}

func (a *KeeneticRouterSpecificAPI) interfaceList(token string) (map[string]keeneticInterfaceMeta, error) {
	resp, err := a.request(http.MethodGet, "/rci/show/interface", token, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var payload map[string]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("invalid local RCI interface list")
	}

	interfaces := make(map[string]keeneticInterfaceMeta, len(payload))
	for interfaceID, raw := range payload {
		var meta keeneticInterfaceMeta
		if err := json.Unmarshal(raw, &meta); err != nil {
			continue
		}

		interfaces[interfaceID] = meta
	}

	return interfaces, nil
}

func (a *KeeneticRouterSpecificAPI) interfaceSystemNames(token string, interfaceIDs []string) (map[string]string, error) {
	if len(interfaceIDs) == 0 {
		return map[string]string{}, nil
	}

	requests := make([]keeneticInterfaceSystemNameRequest, len(interfaceIDs))
	for i, interfaceID := range interfaceIDs {
		requests[i].Show.Interface.Name = interfaceID
		requests[i].Show.Interface.Details = "yes"
		requests[i].Show.Interface.SystemName = "yes"
	}

	body, err := json.Marshal(requests)
	if err != nil {
		return nil, fmt.Errorf("encode interface system-name request: %w", err)
	}

	resp, err := a.request(http.MethodPost, "/rci/", token, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var payload []keeneticInterfaceSystemNameResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("invalid local RCI system names")
	}

	systemNames := make(map[string]string, len(interfaceIDs))
	for i, item := range payload {
		if i >= len(interfaceIDs) {
			break
		}

		systemName := strings.TrimSpace(item.Show.Interface.SystemName)
		if systemName == "" {
			continue
		}

		systemNames[interfaceIDs[i]] = systemName
	}

	return systemNames, nil
}

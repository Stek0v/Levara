package embed

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/embcontract"
)

// ErrCollectionRoute distinguishes an explicitly configured routing failure from
// an ordinary miss. Semantic search must surface this instead of silently falling back.
var ErrCollectionRoute = fmt.Errorf("collection encoder route: %w", store.ErrEmbeddingContractMismatch)

type collectionRoute struct {
	Endpoint   string `json:"endpoint"`
	Version    string `json:"version"`
	QueryAlias bool   `json:"query_alias,omitempty"`
	breaker    *Breaker
}

type collectionRoutes struct {
	primary embcontract.Contract
	byModel map[string]collectionRoute
}

// WithCollectionRoutes binds trusted service URLs to the exact vector-space fingerprints
// selected by an operator. Collection data can select a registered space, never a URL.
func (c *Client) WithCollectionRoutes(raw string, primary embcontract.Contract) (*Client, error) {
	if strings.TrimSpace(raw) == "" {
		return c, nil
	}
	primary = primary.Normalized()
	if c.url == "" || primary.Encoder != c.model || primary.Empty() || primary.Dim <= 0 {
		return nil, fmt.Errorf("collection routing requires a configured primary encoder and dimension")
	}
	routes := map[string]collectionRoute{}
	if err := json.Unmarshal([]byte(raw), &routes); err != nil || routes == nil {
		return nil, fmt.Errorf("invalid LEVARA_EMBEDDING_ROUTES: expected a JSON object of encoder routes")
	}
	for name, route := range routes {
		u, err := url.Parse(route.Endpoint)
		fingerprint, hexErr := hex.DecodeString(strings.TrimPrefix(route.Version, "emb:"))
		if name == "" || name == c.model || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
			u.User != nil || u.Fragment != "" || !strings.HasPrefix(route.Version, "emb:") || hexErr != nil || len(fingerprint) != 12 {
			return nil, fmt.Errorf("invalid collection route for model %q", name)
		}
		route.breaker = NewBreaker(3, 30*time.Second)
		routes[name] = route
	}
	routes[c.model] = collectionRoute{Endpoint: c.url, Version: primary.Fingerprint(), QueryAlias: c.queryAlias, breaker: c.breaker}
	cp := *c
	cp.routes = &collectionRoutes{primary: primary, byModel: routes}
	cp.contract = primary
	return &cp, nil
}

func (c *Client) RoutingEnabled() bool { return c != nil && c.routes != nil }
func (c *Client) Contract() embcontract.Contract {
	if c == nil {
		return embcontract.Contract{}
	}
	return c.contract
}
func (c *Client) ContractVersion() string {
	if !c.RoutingEnabled() {
		return ""
	}
	return c.contract.Fingerprint()
}
func (c *Client) Endpoint() string { return c.url }

// ForCollection uses the primary encoder for a new index and verifies every field
// of an existing index's stored identity before selecting its transport.
func (c *Client) ForCollection(cm *store.CollectionManager, name string) (*Client, error) {
	if !c.RoutingEnabled() {
		return c, nil
	}
	if cm == nil || name == "" {
		return nil, fmt.Errorf("%w: collection name and metadata required for encoder routing", ErrCollectionRoute)
	}
	meta := cm.GetMeta(name)
	if meta == nil {
		if cm.Has(name) {
			return nil, fmt.Errorf("%w: collection %q has no encoder metadata", ErrCollectionRoute, name)
		}
		return c.ForContract(c.routes.primary)
	}
	contract := meta.EmbeddingContract
	if contract == nil || meta.EmbeddingModel != contract.Encoder || meta.EmbeddingDim != contract.Dim ||
		meta.DistanceMetric != contract.Metric || meta.EmbeddingVersion != contract.Fingerprint() {
		return nil, fmt.Errorf("%w: incomplete or inconsistent encoder identity for %q", ErrCollectionRoute, name)
	}
	return c.ForContract(*contract)
}

func (c *Client) ForContract(contract embcontract.Contract) (*Client, error) {
	if !c.RoutingEnabled() {
		return c, nil
	}
	contract = contract.Normalized()
	route, ok := c.routes.byModel[contract.Encoder]
	if !ok || route.Version != contract.Fingerprint() {
		return nil, fmt.Errorf("%w: no configured endpoint for %s (%s)", ErrCollectionRoute, contract.Encoder, contract.Fingerprint())
	}
	cp := *c
	cp.model, cp.url, cp.queryAlias, cp.breaker, cp.contract = contract.Encoder, route.Endpoint, route.QueryAlias, route.breaker, contract
	return &cp, nil
}

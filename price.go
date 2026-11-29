package cloud

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Price is what a model costs, in dollars per million tokens. Writing a prompt into Anthropic's cache costs 1.25 times
// In (the 5-minute cache, the only one Codist uses); reading it back costs CacheRead.
type Price struct {
	In, Out, CacheRead float64
	// Long, when set, is the price of a call whose prompt is over 100,000 tokens (Claude Haiku 5.5).
	Long *Price
}

// Prices are Anthropic's published prices in November 2026. A server-side fallback can answer with another of these
// models, so each call is priced by the model that answered. Where Anthropic gives no cache-read price, it is a tenth
// of In, as for its other models. Other services change their prices too often to keep here: CODIST_CLOUD_PRICE
// gives one.
var Prices = map[string]Price{
	"claude-opus-5-5":   {In: 4, Out: 20, CacheRead: 0.20},
	"claude-opus-5":     {In: 5, Out: 25, CacheRead: 0.50},
	"claude-sonnet-5-5": {In: 2, Out: 10, CacheRead: 0.10},
	"claude-fable-5-2":  {In: 8, Out: 40, CacheRead: 0.20},
	"claude-fable-5-1":  {In: 10, Out: 50, CacheRead: 0.25},
	"claude-haiku-5-5":  {In: 0.10, Out: 0.50, CacheRead: 0.01, Long: &Price{In: 0.50, Out: 2.50, CacheRead: 0.05}},
}

// priceFor is the price of a model: CODIST_CLOUD_PRICE when set ("in,out" or "in,out,cache-read", dollars per million
// tokens), else Prices. ok is false when neither knows it.
func priceFor(name string) (p Price, ok bool, err error) {
	if v := strings.TrimSpace(os.Getenv("CODIST_CLOUD_PRICE")); v != "" {
		p, err := parsePrice(v)
		return p, err == nil, err
	}
	p, ok = Prices[name]
	return p, ok, nil
}

func parsePrice(v string) (Price, error) {
	parts := strings.Split(v, ",")
	if len(parts) < 2 || len(parts) > 3 {
		return Price{}, fmt.Errorf("CODIST_CLOUD_PRICE is %q: give \"in,out\" or \"in,out,cache-read\" in dollars per million tokens, such as \"2.5,10\"", v)
	}
	var n [3]float64
	for i, s := range parts {
		f, err := strconv.ParseFloat(strings.TrimPrefix(strings.TrimSpace(s), "$"), 64)
		if err != nil || f < 0 {
			return Price{}, fmt.Errorf("CODIST_CLOUD_PRICE is %q: %q is not a price in dollars", v, s)
		}
		n[i] = f
	}
	if len(parts) == 2 {
		n[2] = n[0] // no cache price given: a cached token costs as much as any other
	}
	return Price{In: n[0], Out: n[1], CacheRead: n[2]}, nil
}

// Tokens is one call's tokens, split as they are billed. In is the prompt sent anew; CacheWrite and CacheRead are the
// parts of the prompt written to or read from the cache.
type Tokens struct {
	In, CacheWrite, CacheRead, Out int64
}

// Cost is what the tokens cost at this price, in dollars.
func (p Price) Cost(t Tokens) float64 {
	if p.Long != nil && t.In+t.CacheWrite+t.CacheRead > 100_000 {
		p = *p.Long
	}
	return (float64(t.In)*p.In + float64(t.CacheWrite)*p.In*1.25 + float64(t.CacheRead)*p.CacheRead + float64(t.Out)*p.Out) / 1e6
}

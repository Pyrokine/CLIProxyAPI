package config

import (
	"encoding/json"
	"fmt"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestQuotaReservePercent(t *testing.T) {
	for _, n := range []int{-1, 0, 5, 99, 100} {
		data := []byte(fmt.Sprintf(`{"routing":{"quota-reserve-percent":%d}}`, n))
		for _, decode := range []func([]byte, any) error{yaml.Unmarshal, json.Unmarshal} {
			var cfg Config
			err := decode(data, &cfg)
			if (err == nil) != (n >= 0 && n <= 99) || err == nil && cfg.Routing.QuotaReservePercent != n {
				t.Fatalf("reserve %d: %d, %v", n, cfg.Routing.QuotaReservePercent, err)
			}
		}
	}
	var cfg Config
	if err := yaml.Unmarshal([]byte("routing:\n  quota-reserve-percent: 5.5\n"), &cfg); err == nil {
		t.Fatal("fractional percentage was truncated")
	}
}

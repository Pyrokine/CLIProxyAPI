package util

import (
	"math"
	"testing"

	"github.com/tidwall/gjson"
)

func TestGJSONInt64ExactDecimal(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int64
		ok   bool
	}{
		{`3`, 3, true}, {`3.0`, 3, true}, {`1e2`, 100, true}, {`" 1E+2 "`, 100, true},
		{`-0.0e99999999999999999999999999`, 0, true}, {`"-9223372036854775808.000"`, math.MinInt64, true},
		{`9223372036854775807`, math.MaxInt64, true}, {`9.223372036854775807e18`, math.MaxInt64, true},
		{`9007199254740993.0`, 9007199254740993, true}, {`100000000000000000000e-20`, 1, true},
		{`3.00000000000000000001`, 0, false}, {`0.99999999999999999999`, 0, false},
		{`9223372036854775808`, 0, false}, {`-9223372036854775809`, 0, false},
		{`1e999999999999999999999`, 0, false}, {`1e-999999999999999999999`, 0, false},
		{`1e-10000`, 0, false}, {`1.01`, 0, false}, {`"01"`, 0, false}, {`"+3"`, 0, false},
		{`"NaN"`, 0, false}, {`"3x"`, 0, false}, {`true`, 0, false}, {`null`, 0, false}, {`{}`, 0, false},
		{`[]`, 0, false},
	} {
		t.Run(
			tc.raw, func(t *testing.T) {
				got, ok := GJSONInt64(gjson.Parse(tc.raw))
				if ok != tc.ok || ok && got != tc.want {
					t.Fatalf("GJSONInt64(%s) = %d,%v; want %d,%v", tc.raw, got, ok, tc.want, tc.ok)
				}
			},
		)
	}
}

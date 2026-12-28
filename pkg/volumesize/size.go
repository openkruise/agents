/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package volumesize converts Kubernetes volume quantities to whole bytes.
package volumesize

import (
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
)

// Parse rounds a positive capacity up to a whole byte.
func Parse(raw string) (int64, error) {
	normalized := raw
	// ParseQuantity narrows e/E exponent suffixes to int32. Bound the
	// exponent before parsing, without mistaking the E and Ei units for
	// exponents.
	if i := strings.IndexAny(raw, "eE"); i >= 0 && i+1 < len(raw) && raw[i:] != "Ei" {
		exp, err := strconv.ParseInt(raw[i+1:], 10, 64)
		if err != nil || exp > int64(i)+18 {
			return 0, fmt.Errorf("invalid storage size %q: exponent out of range", raw)
		}
		// The mantissa raw[:i] has at most i characters, so a positive
		// mantissa is below 10^i. For a positive mantissa, any exponent
		// below -i yields the same rounded byte count (1 byte) as -i.
		if exp < -int64(i) {
			normalized = raw[:i+1] + "-" + strconv.Itoa(i)
		}
	}
	q, err := resource.ParseQuantity(normalized)
	if err != nil {
		return 0, fmt.Errorf("invalid storage size %q: %w", raw, err)
	}
	if q.Sign() <= 0 {
		return 0, fmt.Errorf("invalid storage size: must be a positive value")
	}
	cmp := q.CmpInt64(math.MaxInt64)
	if cmp > 0 || (cmp == 0 && q.Format == resource.BinarySI && exceedsBinaryLimit(raw)) {
		return 0, fmt.Errorf("invalid storage size %q: exceeds %d bytes", raw, int64(math.MaxInt64))
	}
	return q.Value(), nil
}

// exceedsBinaryLimit reports whether the binary quantity raw exceeds MaxInt64.
// ParseQuantity caps BinarySI quantities at MaxInt64, so check the original
// magnitude to distinguish an exact fit from overflow.
func exceedsBinaryLimit(raw string) bool {
	n := len(raw) - 2 // All BinarySI suffixes have two characters.
	unit := resource.MustParse("1" + raw[n:])
	amount, ok := new(big.Rat).SetString(raw[:n])
	return !ok || amount.Cmp(big.NewRat(math.MaxInt64, unit.Value())) > 0
}

// SPDX-License-Identifier: LGPL-2.1-only
//
// Package lltable provides the 256 "LL" constants of the CRUSH fixed-point
// logarithm. The constants have no formula; they are copied data and are
// licensed under the LGPL-2.1 (see LICENSE and NOTICE in this directory).
// Nothing else lives in this package.
package lltable

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

// Size is the number of entries of the table.
const Size = 256

//go:embed ln_ll_table.json
var data string

// Table decodes and returns the table. It returns a fresh copy on every call.
func Table() ([Size]uint64, error) {
	var doc struct {
		LL []uint64 `json:"LL"`
	}
	var out [Size]uint64
	if err := json.Unmarshal([]byte(data), &doc); err != nil {
		return out, fmt.Errorf("lltable: decode: %w", err)
	}
	if len(doc.LL) != Size {
		return out, fmt.Errorf("lltable: %d entries, want %d", len(doc.LL), Size)
	}
	copy(out[:], doc.LL)
	return out, nil
}

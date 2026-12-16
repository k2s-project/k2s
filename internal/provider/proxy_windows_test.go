// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package provider

import (
	"reflect"
	"testing"
)

func TestSplitCommaSeparatedSplitsEntriesAndDropsEmptyOnes(t *testing.T) {
	actual := splitCommaSeparated([]string{"a.example,b.example", " c.example ", ",", ""})

	expected := []string{"a.example", "b.example", "c.example"}
	if !reflect.DeepEqual(actual, expected) {
		t.Fatalf("expected %v, got %v", expected, actual)
	}
}

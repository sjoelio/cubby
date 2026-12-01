package db

import (
	"reflect"
	"testing"
)

func TestForeignKeysFromGroupsColumns(t *testing.T) {
	got := ForeignKeysFrom([][]string{
		{"a", "s", "t", "x", "s", "r", "id"},
		{"a", "s", "t", "y", "s", "r", "year"},
		{"b", "s", "t", "z", "s", "q", "id"},
		{"a", "s", "u", "x", "s", "t", "id"}, // The same constraint name on another table.
	})
	want := []ForeignKey{
		{"s", "t", []string{"x", "y"}, "s", "r", []string{"id", "year"}},
		{"s", "t", []string{"z"}, "s", "q", []string{"id"}},
		{"s", "u", []string{"x"}, "s", "t", []string{"id"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestFormatFloat(t *testing.T) {
	for v, want := range map[any]string{
		float64(1000000):     "1000000",
		float64(0):           "0",
		float64(1.5):         "1.5",
		float64(-0.25):       "-0.25",
		float32(0.1):         "0.1",
		float64(1e300):       "1e+300",
		float64(1.5e-9):      "1.5e-09",
		float64(123456789.5): "123456789.5",
	} {
		if got := formatValue(v); got != want {
			t.Errorf("%v: got %q, want %q", v, got, want)
		}
	}
}

package main

import (
	"database/sql"
	"slices"
	"testing"
)

// Both drivers that connectionDSN names must be registered, which takes an import
// that nothing else refers to.
func TestDriversRegistered(t *testing.T) {
	for _, kind := range connTypes {
		driver, _, err := connectionDSN(connection{kind: kind, host: "localhost", port: "1"})
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		if !slices.Contains(sql.Drivers(), driver) {
			t.Errorf("%s: driver %q is not registered", kind, driver)
		}
	}
}

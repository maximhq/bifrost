// Command vulngate fails a release when the shipped Go code can reach a
// function with a known vulnerability. An advisory is accepted only by a
// dated entry with a reason in the allow file.
//
// This change holds the report reader and the policy; the command line that
// lists packages and runs them through it follows.
package main

import (
	"fmt"
	"os"
)

// main exits with an error until the command line is in place.
func main() {
	fmt.Fprintln(os.Stderr, "vulngate: the command line is not available yet")
	os.Exit(2)
}

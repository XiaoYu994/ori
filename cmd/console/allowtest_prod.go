//go:build !devtest

package main

import "flag"

func registerAllowTestHostFlag(*flag.FlagSet, string) *[]string {
	var empty []string
	return &empty
}

func validateAllowTestHosts([]string) ([]string, error) {
	return nil, nil
}

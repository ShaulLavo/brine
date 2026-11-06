//go:build !linux

package dropartifact

import "os"

type destination struct{ *os.File }

func openDestination(*os.Root) (*destination, error) { return nil, refuse("artifact.platform") }
func (*destination) create(string) (*os.File, error) { return nil, refuse("artifact.platform") }
func (*destination) mkdir(string) error              { return refuse("artifact.platform") }
func (*extraction) seal() error                      { return refuse("artifact.platform") }

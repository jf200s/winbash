//go:build !windows

package daemon

import (
	"errors"
	"os"
)

var errEndpointUnsupported = errors.New("端点发布需要 Windows 句柄 API")

type endpointFile struct {
	path string
	file *os.File
}

func checkEndpointPath(path string) error {
	return nil
}

func removeEmptyEndpointPath(path string) error {
	return errEndpointUnsupported
}

func openEndpointFile(path string) (*endpointFile, error) {
	return nil, errEndpointUnsupported
}

func (f *endpointFile) verifyPath() error         { return errEndpointUnsupported }
func (f *endpointFile) writeAndSync([]byte) error { return errEndpointUnsupported }
func (f *endpointFile) removeEmpty() error        { return errEndpointUnsupported }
func (f *endpointFile) remove() error             { return errEndpointUnsupported }
func (f *endpointFile) close() error              { return errEndpointUnsupported }

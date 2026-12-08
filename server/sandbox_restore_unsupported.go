//go:build !linux

package server

import "errors"

func (*Server) checkLegacyContainerStopped(string) error {
	return errors.New("checking legacy runtime state before a storage switch requires Linux")
}

func (*Server) unmountLegacySandboxShm(string) error {
	return errors.New(
		"unmounting legacy sandbox shared memory before a storage switch requires Linux",
	)
}

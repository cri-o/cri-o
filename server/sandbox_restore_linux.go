package server

import (
	"path/filepath"

	"github.com/cri-o/cri-o/internal/storage/native"
)

func (s *Server) checkLegacyContainerStopped(id string) error {
	runtime, err := s.StorageRuntimeServer(nil)
	if err != nil {
		return err
	}

	workDir, err := runtime.GetWorkDir(id)
	if err != nil {
		return err
	}

	runDir, err := runtime.GetRunDir(id)
	if err != nil {
		return err
	}

	return native.CheckContainerStoppedAt(workDir, runDir)
}

func (s *Server) unmountLegacySandboxShm(id string) error {
	runtime, err := s.StorageRuntimeServer(nil)
	if err != nil {
		return err
	}

	runDir, err := runtime.GetRunDir(id)
	if err != nil {
		return err
	}

	canonical, err := filepath.EvalSymlinks(runDir)
	if err != nil {
		return err
	}

	return native.UnmountSandboxShmMount(filepath.Join(canonical, "shm"))
}

package server

import (
	"context"
	"fmt"
	"path"
	"time"

	"go.podman.io/storage"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	backend "github.com/cri-o/cri-o/internal/storage"
	crioStorage "github.com/cri-o/cri-o/utils"
)

func getStorageFsInfo(store storage.Store) (*types.ImageFsInfoResponse, error) {
	rootPath := store.GraphRoot()
	imagePath := store.ImageStore()
	storageDriver := store.GraphDriverName()

	var graphRootPath string

	if imagePath == "" {
		graphRootPath = path.Join(rootPath, storageDriver+"-images")
	} else {
		graphRootPath = path.Join(rootPath, storageDriver+"-containers")
	}

	graphUsage, err := getUsage(graphRootPath)
	if err != nil {
		return nil, fmt.Errorf("unable to get usage for %s: %w", graphRootPath, err)
	}

	if imagePath == "" {
		return &types.ImageFsInfoResponse{
			ImageFilesystems:     []*types.FilesystemUsage{graphUsage},
			ContainerFilesystems: []*types.FilesystemUsage{graphUsage},
		}, nil
	}

	resp := &types.ImageFsInfoResponse{
		ContainerFilesystems: []*types.FilesystemUsage{graphUsage},
	}

	imageRoot := path.Join(imagePath, storageDriver+"-images")

	imageUsage, err := getUsage(imageRoot)
	if err != nil {
		return nil, fmt.Errorf("unable to get usage for %s: %w", imageRoot, err)
	}

	resp.ImageFilesystems = []*types.FilesystemUsage{imageUsage}

	return resp, nil
}

// ImageFsInfo returns information of the filesystem that is used to store images.
func (s *Server) ImageFsInfo(
	context.Context,
	*types.ImageFsInfoRequest,
) (*types.ImageFsInfoResponse, error) {
	if rootfs := s.NativeRootfs(); rootfs != nil {
		images, containers, err := rootfs.ImageFilesystemUsage()
		if err != nil {
			return nil, fmt.Errorf("get native image fs info: %w", err)
		}

		timestamp := time.Now().UnixNano()

		return &types.ImageFsInfoResponse{
			ImageFilesystems: []*types.FilesystemUsage{toFilesystemUsage(images, timestamp)},
			ContainerFilesystems: []*types.FilesystemUsage{
				toFilesystemUsage(containers, timestamp),
			},
		}, nil
	}

	// Get the default ImageServer's store. There is no need to manage filesystem
	// info for images managed by the runtime.
	imageServer, err := s.StorageImageServer(nil)
	if err != nil {
		return nil, fmt.Errorf("get image server: %w", err)
	}

	store := imageServer.GetStore()

	fsUsage, err := getStorageFsInfo(store)
	if err != nil {
		return nil, fmt.Errorf("get image fs info %w", err)
	}

	return fsUsage, nil
}

func toFilesystemUsage(usage backend.FilesystemUsage, timestamp int64) *types.FilesystemUsage {
	return &types.FilesystemUsage{
		Timestamp:  timestamp,
		FsId:       &types.FilesystemIdentifier{Mountpoint: usage.Path},
		UsedBytes:  &types.UInt64Value{Value: usage.Bytes},
		InodesUsed: &types.UInt64Value{Value: usage.Inodes},
	}
}

func getUsage(containerPath string) (*types.FilesystemUsage, error) {
	bytes, inodes, err := crioStorage.GetDiskUsageStats(containerPath)
	if err != nil {
		return nil, fmt.Errorf("get disk usage for path %s: %w", containerPath, err)
	}

	return &types.FilesystemUsage{
		Timestamp:  time.Now().UnixNano(),
		FsId:       &types.FilesystemIdentifier{Mountpoint: containerPath},
		UsedBytes:  &types.UInt64Value{Value: bytes},
		InodesUsed: &types.UInt64Value{Value: inodes},
	}, nil
}

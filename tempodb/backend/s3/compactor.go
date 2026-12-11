package s3

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/minio/minio-go/v7"

	"github.com/go-kit/log/level"
	"github.com/google/uuid"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

func (rw *readerWriter) MarkBlockCompacted(blockID uuid.UUID, tenantID string) error {
	if len(tenantID) == 0 {
		return backend.ErrEmptyTenantID
	}
	if blockID == uuid.Nil {
		return backend.ErrEmptyBlockID
	}

	putObjectOptions := getPutObjectOptions(rw)
	metaFileName := backend.MetaFileName(blockID, tenantID, rw.cfg.Prefix)

	// copy meta.json to meta.compacted.json
	// core.CopyObject does not support SSE on src object
	_, err := rw.core.Client.CopyObject(
		context.TODO(),
		minio.CopyDestOptions{
			Bucket:     rw.cfg.Bucket,
			Object:     backend.CompactedMetaFileName(blockID, tenantID, rw.cfg.Prefix),
			Encryption: putObjectOptions.ServerSideEncryption,
			UserTags:   putObjectOptions.UserTags,
			// to set X-Amz-Tagging header, we need to set this flag if tags are present
			ReplaceTags: len(putObjectOptions.UserTags) > 0,
		}, minio.CopySrcOptions{
			Bucket:     rw.cfg.Bucket,
			Object:     metaFileName,
			Encryption: putObjectOptions.ServerSideEncryption,
		},
	)
	if err != nil {
		if minio.ToErrorResponse(err).Code == minio.NoSuchKey {
			// Another compaction or retention pass already retired this block.
			return backend.ErrDoesNotExist
		}
		return fmt.Errorf("error copying obj meta to compacted obj meta: %w", err)
	}

	// delete meta.json
	err = rw.core.RemoveObject(context.TODO(), rw.cfg.Bucket, metaFileName, minio.RemoveObjectOptions{})
	if err != nil && minio.ToErrorResponse(err).Code == minio.NoSuchKey {
		return backend.ErrDoesNotExist
	}
	return err
}

func (rw *readerWriter) ClearBlock(blockID uuid.UUID, tenantID string) error {
	if len(tenantID) == 0 {
		return backend.ErrEmptyTenantID
	}
	if blockID == uuid.Nil {
		return backend.ErrEmptyBlockID
	}

	path := backend.RootPath(blockID, tenantID, rw.cfg.Prefix) + "/"
	level.Debug(rw.logger).Log("msg", "deleting block", "block path", path)

	// ListObjects(bucket, prefix, marker, delimiter string, maxKeys int)
	var objects []minio.ObjectInfo
	useV2 := rw.useListV2.Load()

	if !useV2 {
		res, err := rw.core.ListObjects(rw.cfg.Bucket, path, "", "/", 0)
		if isListV1Unsupported(err) {
			useV2 = true
		} else if err != nil {
			return fmt.Errorf("error listing objects in bucket %s: %w", rw.cfg.Bucket, err)
		} else {
			objects = res.Contents
		}
	}

	if useV2 {
		token := ""
		seen := make(map[string]struct{})

		for {
			res, err := rw.core.ListObjectsV2(rw.cfg.Bucket, path, "", token, "/", 0)

			if err != nil {
				return fmt.Errorf("error listing objects with ListObjectsV2 in bucket %s: %w", rw.cfg.Bucket, err)
			}

			objects = append(objects, res.Contents...)

			if !res.IsTruncated {
				break
			}

			next := res.NextContinuationToken

			if _, exists := seen[next]; next == "" || exists {
				return fmt.Errorf("truncated ListObjectsV2 response without a new continuation token")
			}

			seen[next] = struct{}{}
			token = next
		}

		rw.useListV2.Store(true)
	}

	level.Debug(rw.logger).Log("msg", "listing objects", "found", len(objects))

	for _, obj := range objects {
		err := rw.core.RemoveObject(context.TODO(), rw.cfg.Bucket, obj.Key, minio.RemoveObjectOptions{})
		if err != nil {
			return fmt.Errorf("error deleting obj from s3: %s: %w", obj.Key, err)
		}
	}

	return nil
}

func (rw *readerWriter) CompactedBlockMeta(blockID uuid.UUID, tenantID string) (*backend.CompactedBlockMeta, error) {
	if len(tenantID) == 0 {
		return nil, backend.ErrEmptyTenantID
	}
	if blockID == uuid.Nil {
		return nil, backend.ErrEmptyBlockID
	}

	compactedMetaFileName := backend.CompactedMetaFileName(blockID, tenantID, rw.cfg.Prefix)
	bytes, info, err := rw.readAllWithObjInfo(context.TODO(), compactedMetaFileName)
	if err != nil {
		return nil, readError(err)
	}

	out := &backend.CompactedBlockMeta{}
	err = json.Unmarshal(bytes, out)
	if err != nil {
		return nil, backend.MetaDecodeError(err)
	}
	out.CompactedTime = info.LastModified

	return out, nil
}

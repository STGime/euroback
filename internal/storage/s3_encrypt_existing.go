package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// maxSingleCopyBytes is the largest object a single CopyObject can copy.
const maxSingleCopyBytes = 5 << 30

// EncryptedObjects reports what EncryptExistingObjects did.
type EncryptedObjects struct {
	Objects   int // objects in the bucket
	Rewritten int // copied in place so they are encrypted
	Already   int // were encrypted already
}

// ErrObjectsNotEncrypted means objects were still stored without
// server-side encryption after the rewrite.
var ErrObjectsNotEncrypted = errors.New("objects still not encrypted")

// EncryptExistingObjects rewrites every object in the bucket that is
// stored without server-side encryption, so it is encrypted at rest:
// a copy onto itself (same key) with SSE AES256 and the object's own
// metadata (content type, cache control, user metadata, ...). Switching
// the bucket default on (EnableDefaultEncryption) only covers objects
// written afterwards, so call that first; objects written meanwhile are
// then encrypted already and skipped.
//
// The copy is conditional on the ETag just read (CopySourceIfMatch): an
// object overwritten between the check and the copy is checked again
// rather than replaced by its older content. Idempotent: a second run
// finds everything encrypted and copies nothing. After the pass every
// object is checked again; any still unencrypted object is an error
// wrapping ErrObjectsNotEncrypted.
//
// Servers that don't support server-side encryption (local / CI S3
// servers; never Scaleway) are left as they are: nothing is rewritten.
func (s *S3Client) EncryptExistingObjects(ctx context.Context, bucket string) (EncryptedObjects, error) {
	var res EncryptedObjects
	if !s.isScaleway() {
		slog.Warn("s3 server isn't Scaleway; existing objects left as they are", "bucket", bucket)
		return res, nil
	}
	// A versioned bucket (object-lock buckets always are) would keep the
	// unencrypted version next to the encrypted copy. Only Legal Team
	// buckets get object lock, and they are encrypted from creation.
	if v, err := s.client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String(bucket)}); err != nil {
		return res, fmt.Errorf("read versioning of %s: %w", bucket, err)
	} else if v.Status != "" {
		return res, fmt.Errorf("bucket %s has versioning %s; rewriting in place would keep unencrypted versions", bucket, v.Status)
	}
	keys, err := s.allKeys(ctx, bucket)
	if err != nil {
		return res, err
	}
	res.Objects = len(keys)
	rewritten, already, err := s.forEachKey(ctx, keys, func(ctx context.Context, key string) (bool, error) {
		return s.encryptObject(ctx, bucket, key)
	})
	res.Rewritten, res.Already = rewritten, already
	if err != nil {
		return res, err
	}
	// Check every object again (objects added meanwhile included).
	keys, err = s.allKeys(ctx, bucket)
	if err != nil {
		return res, err
	}
	left, _, err := s.forEachKey(ctx, keys, func(ctx context.Context, key string) (bool, error) {
		head, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		if err != nil {
			if isNotFound(err) {
				return false, nil // deleted meanwhile
			}
			return false, fmt.Errorf("check object in %s: %w", bucket, err)
		}
		return head.ServerSideEncryption == "", nil
	})
	if err != nil {
		return res, err
	}
	if left > 0 {
		return res, fmt.Errorf("bucket %s: %d of %d %w", bucket, left, len(keys), ErrObjectsNotEncrypted)
	}
	slog.Info("s3 existing objects encrypted", "bucket", bucket,
		"objects", res.Objects, "rewritten", res.Rewritten, "already", res.Already)
	return res, nil
}

// encryptParallel is how many objects are handled at once (one copy
// takes ~0.1 s; measured ~20 objects/s for 8 at a time on Scaleway).
const encryptParallel = 8

// forEachKey runs fn for the keys, encryptParallel at a time, and stops
// at the first error. It counts the keys fn answered true (yes) and
// false (no) for.
func (s *S3Client) forEachKey(ctx context.Context, keys []string, fn func(context.Context, string) (bool, error)) (yes, no int, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	work := make(chan string)
	type result struct {
		rewritten bool
		err       error
	}
	results := make(chan result)
	var wg sync.WaitGroup
	for i := 0; i < encryptParallel; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for key := range work {
				r, err := fn(ctx, key)
				results <- result{r, err}
			}
		}()
	}
	go func() {
		defer close(work)
		for _, key := range keys {
			select {
			case work <- key:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() { wg.Wait(); close(results) }()
	for r := range results {
		switch {
		case r.err != nil:
			if err == nil {
				err = r.err
				cancel()
			}
		case r.rewritten:
			yes++
		default:
			no++
		}
	}
	return yes, no, err
}

// encryptObject rewrites one object if it isn't encrypted. It reports
// whether it rewrote it. A missing object (deleted meanwhile) counts as
// done.
func (s *S3Client) encryptObject(ctx context.Context, bucket, key string) (bool, error) {
	for attempt := 0; attempt < 3; attempt++ {
		head, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		if err != nil {
			if isNotFound(err) {
				return false, nil
			}
			return false, fmt.Errorf("read object in %s: %w", bucket, err)
		}
		if head.ServerSideEncryption != "" {
			return false, nil
		}
		// The platform has no multipart uploads, so objects stay within a
		// single PUT's 5 GB; this guards against one made outside it.
		if aws.ToInt64(head.ContentLength) > maxSingleCopyBytes {
			return false, fmt.Errorf("object in %s is larger than 5 GB; rewrite it by hand", bucket)
		}
		_, err = s.client.CopyObject(ctx, &s3.CopyObjectInput{
			Bucket:               aws.String(bucket),
			Key:                  aws.String(key),
			CopySource:           aws.String(copySource(bucket, key)),
			CopySourceIfMatch:    head.ETag,
			MetadataDirective:    types.MetadataDirectiveCopy,
			ServerSideEncryption: types.ServerSideEncryptionAes256,
		})
		if err == nil {
			return true, nil
		}
		if isNotFound(err) {
			return false, nil
		}
		if isPreconditionFailed(err) {
			continue // changed since the check: look again
		}
		return false, fmt.Errorf("rewrite object in %s: %w", bucket, err)
	}
	return false, fmt.Errorf("object in %s kept changing during the rewrite", bucket)
}

func (s *S3Client) allKeys(ctx context.Context, bucket string) ([]string, error) {
	var keys []string
	p := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list objects in %s: %w", bucket, err)
		}
		for _, o := range page.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
	}
	return keys, nil
}

func isNotFound(err error) bool {
	var nf *types.NotFound
	var nk *types.NoSuchKey
	if errors.As(err, &nf) || errors.As(err, &nk) {
		return true
	}
	var api smithy.APIError
	return errors.As(err, &api) && (api.ErrorCode() == "NotFound" || api.ErrorCode() == "NoSuchKey")
}

func isPreconditionFailed(err error) bool {
	var api smithy.APIError
	return errors.As(err, &api) && api.ErrorCode() == "PreconditionFailed"
}

// copySource is the x-amz-copy-source value: bucket and key URL-escaped,
// "+" included (PathEscape leaves it, and S3 servers may read it as a
// space).
func copySource(bucket, key string) string {
	return url.PathEscape(bucket) + "/" + strings.ReplaceAll(url.PathEscape(key), "+", "%2B")
}

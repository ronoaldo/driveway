package drive

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
)

const defaultContentMime = "application/octet-stream"

// UploadNewFile creates a new file on Google Drive using multipart upload for files <= resumableThreshold
// or chunked resumable upload for larger files or unknown sizes (size < 0).
// If targetDriveMime is non-empty (e.g., DocMime), Google Drive converts the uploaded content into that Workspace type.
func (c *HTTPClient) UploadNewFile(
	ctx context.Context,
	name, parentID, contentMime, targetDriveMime string,
	r io.Reader,
	size int64,
) (*RemoteFile, error) {
	if parentID != "" {
		if err := validateFileID(parentID); err != nil {
			return nil, err
		}
	}
	if contentMime == "" {
		contentMime = defaultContentMime
	}
	meta := map[string]any{
		"name": name,
	}
	if parentID != "" {
		meta["parents"] = []string{parentID}
	}
	if targetDriveMime != "" {
		meta["mimeType"] = targetDriveMime
	}

	if size >= 0 && size <= c.resumableThreshold {
		return c.uploadMultipart(ctx, http.MethodPost, "/files", meta, contentMime, r)
	}
	return c.uploadResumable(ctx, http.MethodPost, "/files", meta, contentMime, r, size)
}

// UpdateFileContent replaces the content of an existing Drive file (binary or Google Workspace via ODF/OOXML).
// It uses multipart upload for files <= resumableThreshold or resumable upload otherwise.
func (c *HTTPClient) UpdateFileContent(
	ctx context.Context,
	fileID, contentMime string,
	r io.Reader,
	size int64,
) (*RemoteFile, error) {
	if err := validateFileID(fileID); err != nil {
		return nil, err
	}
	if contentMime == "" {
		contentMime = defaultContentMime
	}
	meta := map[string]any{}
	endpointPath := "/files/" + url.PathEscape(fileID)

	if size >= 0 && size <= c.resumableThreshold {
		return c.uploadMultipart(ctx, http.MethodPatch, endpointPath, meta, contentMime, r)
	}
	return c.uploadResumable(ctx, http.MethodPatch, endpointPath, meta, contentMime, r, size)
}

func (c *HTTPClient) uploadMultipart(
	ctx context.Context,
	method, endpointPath string,
	meta map[string]any,
	contentMime string,
	r io.Reader,
) (*RemoteFile, error) {
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return nil, fmt.Errorf("drive: marshal upload metadata: %w", err)
	}

	var fileBytes []byte
	if r != nil {
		limit := int64(math.MaxInt64)
		if c.resumableThreshold < math.MaxInt64 {
			limit = c.resumableThreshold + 1
		}
		if limit < 1 {
			limit = 1
		}
		fileBytes, err = io.ReadAll(io.LimitReader(r, limit))
		if err != nil {
			return nil, fmt.Errorf("drive: read upload content: %w", err)
		}
		if int64(len(fileBytes)) > c.resumableThreshold {
			return nil, fmt.Errorf("drive: upload content exceeds multipart threshold (%d bytes)", c.resumableThreshold)
		}
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	metaHeader := make(textproto.MIMEHeader)
	metaHeader.Set("Content-Type", "application/json; charset=UTF-8")
	metaPart, err := mw.CreatePart(metaHeader)
	if err != nil {
		return nil, fmt.Errorf("drive: create metadata part: %w", err)
	}
	if _, err := metaPart.Write(metaBytes); err != nil {
		return nil, fmt.Errorf("drive: write metadata part: %w", err)
	}

	mediaHeader := make(textproto.MIMEHeader)
	mediaHeader.Set("Content-Type", contentMime)
	mediaPart, err := mw.CreatePart(mediaHeader)
	if err != nil {
		return nil, fmt.Errorf("drive: create media part: %w", err)
	}
	if _, err := mediaPart.Write(fileBytes); err != nil {
		return nil, fmt.Errorf("drive: write media part: %w", err)
	}

	if err := mw.Close(); err != nil {
		return nil, fmt.Errorf("drive: finalize multipart body: %w", err)
	}

	q := url.Values{
		"uploadType":        {"multipart"},
		"fields":            {fileFields},
		"supportsAllDrives": {"true"},
	}
	endpoint := c.uploadURL + endpointPath + "?" + q.Encode()
	contentType := "multipart/related; boundary=" + mw.Boundary()
	payload := body.Bytes()

	resp, err := c.doWithRetry(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Accept", "application/json")
		req.ContentLength = int64(len(payload))
		return req, nil
	}, isStatus2xx)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	return decodeRemoteFile(resp.Body)
}

func (c *HTTPClient) uploadResumable(
	ctx context.Context,
	method, endpointPath string,
	meta map[string]any,
	contentMime string,
	r io.Reader,
	size int64,
) (*RemoteFile, error) {
	sessionURI, err := c.initiateResumableSession(ctx, method, endpointPath, meta, contentMime, size)
	if err != nil {
		return nil, err
	}

	if r == nil {
		r = bytes.NewReader(nil)
	}
	br := bufio.NewReader(r)

	chunkSize := c.chunkSize
	if chunkSize <= 0 {
		chunkSize = defaultChunkSize
	}
	chunkBuf := make([]byte, chunkSize)

	var offset int64
	for {
		n, readErr := io.ReadFull(br, chunkBuf)
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			return nil, fmt.Errorf("drive: read upload chunk: %w", readErr)
		}

		// Empty file or finalization when stream ended right after a full chunk.
		if n == 0 && errors.Is(readErr, io.EOF) {
			contentRange := fmt.Sprintf("bytes */%d", offset)
			rf, completed, _, err := c.uploadChunk(ctx, sessionURI, contentMime, contentRange, nil)
			if err != nil {
				return nil, err
			}
			if !completed {
				return nil, errors.New("drive: resumable upload did not complete after finalizing empty/EOF range")
			}
			return rf, nil
		}

		var (
			isFinal   bool
			totalSize int64 = -1
		)
		if errors.Is(readErr, io.ErrUnexpectedEOF) {
			isFinal = true
			totalSize = offset + int64(n)
		} else if size >= 0 {
			totalSize = size
			if offset+int64(n) >= size {
				isFinal = true
			}
		} else {
			// Unknown total size: peek 1 byte to detect whether this full chunk is the last one.
			_, peekErr := br.Peek(1)
			if errors.Is(peekErr, io.EOF) {
				isFinal = true
				totalSize = offset + int64(n)
			} else if peekErr != nil {
				return nil, fmt.Errorf("drive: peek upload stream: %w", peekErr)
			}
		}

		chunk := chunkBuf[:n]
		for sentInChunk := 0; sentInChunk < len(chunk); {
			part := chunk[sentInChunk:]
			partStart := offset + int64(sentInChunk)
			partEnd := partStart + int64(len(part)) - 1

			var contentRange string
			if totalSize >= 0 {
				contentRange = fmt.Sprintf("bytes %d-%d/%d", partStart, partEnd, totalSize)
			} else {
				contentRange = fmt.Sprintf("bytes %d-%d/*", partStart, partEnd)
			}

			rf, completed, ackedEnd, err := c.uploadChunk(ctx, sessionURI, contentMime, contentRange, part)
			if err != nil {
				return nil, err
			}
			if completed {
				return rf, nil
			}

			// HTTP 308 Resume Incomplete: advance according to server Range header if present.
			if ackedEnd >= 0 {
				nextOffset := ackedEnd + 1
				if nextOffset <= partStart {
					return nil, fmt.Errorf("drive: resumable upload made no progress (acked up to %d, expected >= %d)", ackedEnd, partStart)
				}
				advance := int(nextOffset - offset)
				if advance > len(chunk) {
					return nil, fmt.Errorf("drive: server claimed to ack more bytes (%d) than were sent (%d)", nextOffset, offset+int64(len(chunk)))
				}
				sentInChunk = advance
			} else {
				sentInChunk += len(part)
			}
		}

		offset += int64(n)
		if isFinal {
			return nil, errors.New("drive: resumable upload returned 308 on final chunk")
		}
	}
}

func (c *HTTPClient) initiateResumableSession(
	ctx context.Context,
	method, endpointPath string,
	meta map[string]any,
	contentMime string,
	size int64,
) (string, error) {
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return "", fmt.Errorf("drive: marshal resumable metadata: %w", err)
	}

	q := url.Values{
		"uploadType":        {"resumable"},
		"fields":            {fileFields},
		"supportsAllDrives": {"true"},
	}
	endpoint := c.uploadURL + endpointPath + "?" + q.Encode()

	resp, err := c.doWithRetry(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(metaBytes))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json; charset=UTF-8")
		req.Header.Set("X-Upload-Content-Type", contentMime)
		if size >= 0 {
			req.Header.Set("X-Upload-Content-Length", strconv.FormatInt(size, 10))
		}
		req.ContentLength = int64(len(metaBytes))
		return req, nil
	}, isStatus2xx)
	if err != nil {
		return "", err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
	_ = resp.Body.Close()

	location := resp.Header.Get("Location")
	if location == "" {
		return "", errors.New("drive: resumable upload initiation missing Location header")
	}

	// Resolve relative Location URIs against uploadURL and validate scheme/host.
	base, err := url.Parse(c.uploadURL)
	if err != nil {
		return "", fmt.Errorf("drive: parse uploadURL: %w", err)
	}
	locURL, err := url.Parse(location)
	if err != nil {
		return "", fmt.Errorf("drive: invalid resumable Location header: %w", err)
	}
	resolved := base.ResolveReference(locURL).String()
	trustedLocation, err := c.validateTrustedURL(resolved, c.uploadURL)
	if err != nil {
		return "", fmt.Errorf("drive: untrusted resumable Location header: %w", err)
	}
	return trustedLocation, nil
}

func (c *HTTPClient) uploadChunk(
	ctx context.Context,
	sessionURI, contentMime, contentRange string,
	data []byte,
) (rf *RemoteFile, completed bool, ackedEnd int64, err error) {
	acceptUpload := func(code int) bool {
		return code == http.StatusOK || code == http.StatusCreated || code == http.StatusPermanentRedirect
	}

	resp, err := c.doWithRetry(ctx, func() (*http.Request, error) {
		var body io.Reader
		if len(data) > 0 {
			body = bytes.NewReader(data)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURI, body)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", contentMime)
		req.Header.Set("Content-Range", contentRange)
		req.ContentLength = int64(len(data))
		return req, nil
	}, acceptUpload)
	if err != nil {
		return nil, false, -1, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusPermanentRedirect {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		return nil, false, parseRangeEnd(resp.Header.Get("Range")), nil
	}

	rf, err = decodeRemoteFile(resp.Body)
	if err != nil {
		return nil, false, -1, err
	}
	return rf, true, -1, nil
}

// parseRangeEnd parses a Google Drive 308 Range header such as "bytes=0-4194303" and returns the end byte.
// Returns -1 if the header is missing or unparseable.
func parseRangeEnd(rangeHdr string) int64 {
	rangeHdr = strings.TrimSpace(rangeHdr)
	if rangeHdr == "" {
		return -1
	}
	rangeHdr = strings.TrimPrefix(rangeHdr, "bytes=")
	_, endStr, ok := strings.Cut(rangeHdr, "-")
	if !ok {
		return -1
	}
	end, err := strconv.ParseInt(strings.TrimSpace(endStr), 10, 64)
	if err != nil {
		return -1
	}
	return end
}

func decodeRemoteFile(r io.Reader) (*RemoteFile, error) {
	var af apiFile
	if err := json.NewDecoder(io.LimitReader(r, maxJSONResponseBytes)).Decode(&af); err != nil {
		return nil, fmt.Errorf("drive: decode remote file JSON: %w", err)
	}
	rf, err := af.toRemoteFile()
	if err != nil {
		return nil, err
	}
	return &rf, nil
}

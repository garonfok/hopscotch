package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

var (
	ErrNotFound       = errors.New("not found")
	ErrFileTooLarge   = errors.New("file exceeds maximum allowed size")
	ErrOffsetMismatch = errors.New("upload offset mismatch")
	ErrSizeMismatch   = errors.New("uploaded size does not match expected size")
)

type FileMeta struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Size       int64     `json:"size"`
	UploadedAt time.Time `json:"uploaded_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

type UploadSession struct {
	ID           string
	Name         string
	ExpectedSize int64 // -1 if unknown
	Offset       int64
	TTL          time.Duration
	CreatedAt    time.Time
	LastActivity time.Time
	mu           sync.Mutex
}

type Store struct {
	mu       sync.RWMutex
	dataDir  string
	filesDir string
	tmpDir   string
	metaPath string
	secret   []byte
	files    map[string]*FileMeta

	uploadsMu sync.Mutex
	uploads   map[string]*UploadSession

	bufPool sync.Pool
}

func NewStore(dataDir string) (*Store, error) {
	filesDir := filepath.Join(dataDir, "files")
	tmpDir := filepath.Join(dataDir, "tmp")

	for _, dir := range []string{dataDir, filesDir, tmpDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("create dir %s: %w", dir, err)
		}
	}

	secret, err := loadOrCreateSecret(filepath.Join(dataDir, ".secret"))
	if err != nil {
		return nil, fmt.Errorf("init secret: %w", err)
	}

	s := &Store{
		dataDir:  dataDir,
		filesDir: filesDir,
		tmpDir:   tmpDir,
		metaPath: filepath.Join(dataDir, "metadata.json"),
		secret:   secret,
		files:    make(map[string]*FileMeta),
		uploads:  make(map[string]*UploadSession),
		bufPool: sync.Pool{
			New: func() any {
				b := make([]byte, 1<<20) // 1 MiB streaming buffer
				return &b
			},
		},
	}

	if err := s.loadAndReconcile(); err != nil {
		return nil, err
	}
	return s, nil
}

func loadOrCreateSecret(p string) ([]byte, error) {
	if b, err := os.ReadFile(p); err == nil {
		trimmed := strings.TrimSpace(string(b))
		if decoded, err := hex.DecodeString(trimmed); err == nil && len(decoded) >= 32 {
			return decoded, nil
		}
	}

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	encoded := hex.EncodeToString(raw)
	if err := os.WriteFile(p, []byte(encoded+"\n"), 0o600); err != nil {
		return nil, err
	}
	return raw, nil
}

func (s *Store) Secret() []byte {
	return s.secret
}

func (s *Store) loadAndReconcile() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if data, err := os.ReadFile(s.metaPath); err == nil {
		var list []*FileMeta
		if err := json.Unmarshal(data, &list); err != nil {
			return fmt.Errorf("parse metadata.json: %w", err)
		}
		now := time.Now()
		for _, f := range list {
			if f == nil || !isValidID(f.ID) {
				continue
			}
			if now.After(f.ExpiresAt) {
				_ = os.Remove(s.filePath(f.ID))
				continue
			}
			info, err := os.Stat(s.filePath(f.ID))
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			f.Size = info.Size()
			s.files[f.ID] = f
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read metadata.json: %w", err)
	}

	// Remove orphaned files in files/ that are not tracked in metadata.json.
	if entries, err := os.ReadDir(s.filesDir); err == nil {
		for _, entry := range entries {
			if _, ok := s.files[entry.Name()]; !ok {
				_ = os.Remove(filepath.Join(s.filesDir, entry.Name()))
			}
		}
	}

	// Clean any leftover partial uploads from before a restart.
	if entries, err := os.ReadDir(s.tmpDir); err == nil {
		for _, entry := range entries {
			_ = os.Remove(filepath.Join(s.tmpDir, entry.Name()))
		}
	}

	return s.saveMetaLocked()
}

func (s *Store) saveMetaLocked() error {
	list := make([]*FileMeta, 0, len(s.files))
	for _, f := range s.files {
		list = append(list, f)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].UploadedAt.After(list[j].UploadedAt)
	})

	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}

	tmpPath := s.metaPath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, s.metaPath)
}

func (s *Store) filePath(id string) string {
	return filepath.Join(s.filesDir, id)
}

func (s *Store) tempPath(id string) string {
	return filepath.Join(s.tmpDir, id+".part")
}

func generateID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func isValidID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func (s *Store) List() []FileMeta {
	s.mu.RLock()
	defer s.mu.RUnlock()

	now := time.Now()
	out := make([]FileMeta, 0, len(s.files))
	for _, f := range s.files {
		if now.After(f.ExpiresAt) {
			continue
		}
		out = append(out, *f)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UploadedAt.Equal(out[j].UploadedAt) {
			return out[i].ID > out[j].ID
		}
		return out[i].UploadedAt.After(out[j].UploadedAt)
	})
	return out
}

func (s *Store) Get(id string) (FileMeta, string, error) {
	if !isValidID(id) {
		return FileMeta{}, "", ErrNotFound
	}
	s.mu.RLock()
	f, ok := s.files[id]
	if !ok || time.Now().After(f.ExpiresAt) {
		s.mu.RUnlock()
		return FileMeta{}, "", ErrNotFound
	}
	meta := *f
	s.mu.RUnlock()
	return meta, s.filePath(meta.ID), nil
}

func (s *Store) Delete(id string) error {
	if !isValidID(id) {
		return ErrNotFound
	}
	s.mu.Lock()
	if _, ok := s.files[id]; !ok {
		s.mu.Unlock()
		return ErrNotFound
	}
	delete(s.files, id)
	err := s.saveMetaLocked()
	s.mu.Unlock()

	if rmErr := os.Remove(s.filePath(id)); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		log.Printf("warning: failed removing file %s: %v", id, rmErr)
	}
	return err
}

func (s *Store) PurgeExpired() int {
	now := time.Now()
	var expiredIDs []string

	s.mu.Lock()
	for id, f := range s.files {
		if now.After(f.ExpiresAt) {
			expiredIDs = append(expiredIDs, id)
			delete(s.files, id)
		}
	}
	if len(expiredIDs) > 0 {
		if err := s.saveMetaLocked(); err != nil {
			log.Printf("warning: failed saving metadata after purge: %v", err)
		}
	}
	s.mu.Unlock()

	for _, id := range expiredIDs {
		if err := os.Remove(s.filePath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("warning: failed removing expired file %s: %v", id, err)
		}
	}
	return len(expiredIDs)
}

func (s *Store) PurgeStaleUploads(maxIdle time.Duration) int {
	cutoff := time.Now().Add(-maxIdle)
	var stale []*UploadSession

	s.uploadsMu.Lock()
	for id, sess := range s.uploads {
		sess.mu.Lock()
		isStale := sess.LastActivity.Before(cutoff)
		sess.mu.Unlock()
		if isStale {
			stale = append(stale, sess)
			delete(s.uploads, id)
		}
	}
	s.uploadsMu.Unlock()

	for _, sess := range stale {
		_ = os.Remove(s.tempPath(sess.ID))
	}
	return len(stale)
}

func (s *Store) CreateUpload(rawName string, expectedSize int64, ttl time.Duration, maxSize int64) (*UploadSession, error) {
	if expectedSize < -1 {
		return nil, errors.New("invalid size")
	}
	if maxSize > 0 && expectedSize > maxSize {
		return nil, ErrFileTooLarge
	}

	id, err := generateID()
	if err != nil {
		return nil, err
	}

	f, err := os.OpenFile(s.tempPath(id), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o640)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(s.tempPath(id))
		return nil, err
	}

	now := time.Now()
	sess := &UploadSession{
		ID:           id,
		Name:         sanitizeFilename(rawName),
		ExpectedSize: expectedSize,
		Offset:       0,
		TTL:          ttl,
		CreatedAt:    now,
		LastActivity: now,
	}

	s.uploadsMu.Lock()
	s.uploads[id] = sess
	s.uploadsMu.Unlock()

	return sess, nil
}

func (s *Store) GetUploadOffset(id string) (int64, error) {
	if !isValidID(id) {
		return 0, ErrNotFound
	}
	s.uploadsMu.Lock()
	sess, ok := s.uploads[id]
	s.uploadsMu.Unlock()
	if !ok {
		return 0, ErrNotFound
	}

	sess.mu.Lock()
	offset := sess.Offset
	sess.mu.Unlock()
	return offset, nil
}

// AppendChunk streams data from r directly onto disk at the expected byte offset.
func (s *Store) AppendChunk(id string, expectedOffset int64, r io.Reader, maxSize int64) (int64, error) {
	if !isValidID(id) {
		return 0, ErrNotFound
	}
	s.uploadsMu.Lock()
	sess, ok := s.uploads[id]
	s.uploadsMu.Unlock()
	if !ok {
		return 0, ErrNotFound
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()

	if expectedOffset != sess.Offset {
		return sess.Offset, ErrOffsetMismatch
	}

	f, err := os.OpenFile(s.tempPath(id), os.O_WRONLY, 0o640)
	if err != nil {
		return sess.Offset, err
	}
	defer f.Close()

	if _, err := f.Seek(sess.Offset, io.SeekStart); err != nil {
		return sess.Offset, err
	}

	var src io.Reader = r
	var limit int64 = -1
	if maxSize > 0 {
		remaining := maxSize - sess.Offset
		if remaining < 0 {
			return sess.Offset, ErrFileTooLarge
		}
		limit = remaining
		src = io.LimitReader(r, remaining+1)
	}
	if sess.ExpectedSize >= 0 {
		remExpected := sess.ExpectedSize - sess.Offset
		if remExpected < 0 {
			return sess.Offset, ErrSizeMismatch
		}
		if limit < 0 || remExpected < limit {
			limit = remExpected
			src = io.LimitReader(r, remExpected+1)
		}
	}

	bufPtr := s.bufPool.Get().(*[]byte)
	defer s.bufPool.Put(bufPtr)

	written, copyErr := io.CopyBuffer(f, src, *bufPtr)
	sess.LastActivity = time.Now()

	if limit >= 0 && written > limit {
		// Truncate excess and fail.
		_ = f.Truncate(sess.Offset)
		if maxSize > 0 && sess.Offset+written > maxSize {
			return sess.Offset, ErrFileTooLarge
		}
		return sess.Offset, ErrSizeMismatch
	}

	sess.Offset += written
	if copyErr != nil {
		return sess.Offset, copyErr
	}
	return sess.Offset, nil
}

func (s *Store) CompleteUpload(id string) (FileMeta, error) {
	if !isValidID(id) {
		return FileMeta{}, ErrNotFound
	}

	s.uploadsMu.Lock()
	sess, ok := s.uploads[id]
	if ok {
		delete(s.uploads, id)
	}
	s.uploadsMu.Unlock()
	if !ok {
		return FileMeta{}, ErrNotFound
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()

	if sess.ExpectedSize >= 0 && sess.Offset != sess.ExpectedSize {
		_ = os.Remove(s.tempPath(id))
		return FileMeta{}, ErrSizeMismatch
	}

	return s.finalizeTempFile(s.tempPath(id), sess.Name, sess.Offset, sess.TTL)
}

func (s *Store) CancelUpload(id string) {
	if !isValidID(id) {
		return
	}
	s.uploadsMu.Lock()
	sess, ok := s.uploads[id]
	if ok {
		delete(s.uploads, id)
	}
	s.uploadsMu.Unlock()

	if ok {
		sess.mu.Lock()
		_ = os.Remove(s.tempPath(id))
		sess.mu.Unlock()
	}
}

// SaveDirect streams a single-request upload straight to disk (for curl/scripts).
func (s *Store) SaveDirect(rawName string, r io.Reader, ttl time.Duration, maxSize int64) (FileMeta, error) {
	tmpID, err := generateID()
	if err != nil {
		return FileMeta{}, err
	}
	tmpPath := s.tempPath(tmpID)

	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o640)
	if err != nil {
		return FileMeta{}, err
	}

	var src io.Reader = r
	if maxSize > 0 {
		src = io.LimitReader(r, maxSize+1)
	}

	bufPtr := s.bufPool.Get().(*[]byte)
	written, copyErr := io.CopyBuffer(f, src, *bufPtr)
	s.bufPool.Put(bufPtr)

	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmpPath)
		return FileMeta{}, copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return FileMeta{}, closeErr
	}
	if maxSize > 0 && written > maxSize {
		_ = os.Remove(tmpPath)
		return FileMeta{}, ErrFileTooLarge
	}

	return s.finalizeTempFile(tmpPath, sanitizeFilename(rawName), written, ttl)
}

func (s *Store) finalizeTempFile(tmpPath, cleanName string, size int64, ttl time.Duration) (FileMeta, error) {
	fileID, err := generateID()
	if err != nil {
		_ = os.Remove(tmpPath)
		return FileMeta{}, err
	}

	dstPath := s.filePath(fileID)
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return FileMeta{}, err
	}

	now := time.Now()
	s.mu.Lock()
	finalName := s.resolveCollisionLocked(cleanName, now)
	meta := &FileMeta{
		ID:         fileID,
		Name:       finalName,
		Size:       size,
		UploadedAt: now,
		ExpiresAt:  now.Add(ttl),
	}
	s.files[fileID] = meta
	err = s.saveMetaLocked()
	if err != nil {
		delete(s.files, fileID)
	}
	s.mu.Unlock()

	if err != nil {
		_ = os.Remove(dstPath)
		return FileMeta{}, err
	}
	return *meta, nil
}

func (s *Store) resolveCollisionLocked(name string, now time.Time) string {
	existing := make(map[string]struct{}, len(s.files))
	for _, f := range s.files {
		if now.After(f.ExpiresAt) {
			continue
		}
		existing[strings.ToLower(f.Name)] = struct{}{}
	}

	if _, taken := existing[strings.ToLower(name)]; !taken {
		return name
	}

	stem, ext := splitFilename(name)
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s (%d)%s", stem, i, ext)
		if _, taken := existing[strings.ToLower(candidate)]; !taken {
			return candidate
		}
	}
}

func splitFilename(name string) (stem, ext string) {
	lower := strings.ToLower(name)
	for _, compound := range []string{".tar.gz", ".tar.bz2", ".tar.xz", ".tar.zst", ".tar.lz4"} {
		if strings.HasSuffix(lower, compound) && len(name) > len(compound) {
			return name[:len(name)-len(compound)], name[len(name)-len(compound):]
		}
	}
	dot := strings.LastIndexByte(name, '.')
	// Leading dot (e.g., ".gitignore") or trailing dot has no extension.
	if dot <= 0 || dot == len(name)-1 {
		return name, ""
	}
	return name[:dot], name[dot:]
}

func sanitizeFilename(raw string) string {
	s := strings.ReplaceAll(raw, "\\", "/")
	s = path.Base(s)

	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			continue
		}
		b.WriteRune(r)
	}
	s = strings.TrimSpace(b.String())
	if s == "" || s == "." || s == ".." {
		return "unnamed"
	}

	const maxBytes = 240
	if len(s) > maxBytes {
		stem, ext := splitFilename(s)
		if len(ext) >= maxBytes-1 {
			ext = ""
			stem = s
		}
		limit := maxBytes - len(ext)
		stem = truncateUTF8(stem, limit)
		s = strings.TrimSpace(stem) + ext
		if s == "" || s == "." || s == ".." {
			return "unnamed"
		}
	}
	return s
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	if n == 0 && maxBytes > 0 {
		_, size := utf8.DecodeRuneInString(s)
		if size <= maxBytes {
			return s[:size]
		}
		return ""
	}
	return s[:n]
}

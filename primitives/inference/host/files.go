package host

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	api "github.com/catalystcommunity/magi/primitives/inference/api"
)

// Model file formats in the status.
const (
	formatGGUF        = "gguf"
	formatAdapterGGUF = "adapter-gguf"
	formatSafetensors = "safetensors"
)

// rescanEvery is how often the host looks at its model directories again.
const rescanEvery = time.Minute

// hashTries limits the hashes of a file that changes while the host hashes
// it, for example a download. The next scan tries again.
const hashTries = 3

// modelFiles finds the model files of the host and hashes them in the
// background. A status reads the last report and never waits for a hash.
// The sha256 of a large file takes minutes, so the host keeps each hash in
// a cache file, keyed by path, size, and modification time.
type modelFiles struct {
	engines []Engine
	dirs    []string // more model directories of the config
	cache   string   // the cache file; "" keeps the hashes in memory only
	log     *slog.Logger
	// hash gives the sha256 of a file. A test replaces it to count or to
	// hold the hashes.
	hash func(ctx context.Context, path string) (string, error)

	mu     sync.Mutex
	loaded bool
	known  map[string]hashEntry // by absolute path
	failed map[string]hashEntry // the files that the host could not read
	report []api.ModelFile      // the last scan
}

// hashEntry is the hash of one file, or the error of its hash.
type hashEntry struct {
	Size    int64  `json:"size"`
	MtimeNs int64  `json:"mtime_ns"`
	Sha256  string `json:"sha256,omitempty"`
	Err     string `json:"-"`
}

// fileStat is one file as the host saw it.
type fileStat struct {
	path    string
	size    int64
	mtimeNs int64
}

func (s fileStat) matches(e hashEntry) bool { return e.Size == s.size && e.MtimeNs == s.mtimeNs }

// modelItem is one model file of a report: a GGUF file, or a directory of
// safetensors files.
type modelItem struct {
	dir, rel, format string
	files            []fileStat
	engines          []string
}

func newModelFiles(engines []Engine, dirs []string, cache string, log *slog.Logger) *modelFiles {
	return &modelFiles{engines: engines, dirs: dirs, cache: cache, log: log, hash: sha256File,
		known: map[string]hashEntry{}, failed: map[string]hashEntry{}}
}

// Report gives the model files of the last scan.
func (m *modelFiles) Report() []api.ModelFile {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]api.ModelFile, len(m.report))
	copy(out, m.report)
	return out
}

// hashOf gives the known sha256 of a file that did not change since the
// hash.
func (m *modelFiles) hashOf(path string) (string, bool) {
	f, err := statFile(path)
	if err != nil {
		return "", false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.known[path]; ok && f.matches(e) {
		return e.Sha256, true
	}
	return "", false
}

// remember keeps the sha256 of a file that the host just checked (a
// download), so that the background does not hash it again.
func (m *modelFiles) remember(path, sum string) {
	f, err := statFile(path)
	if err != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.known[path] = hashEntry{Size: f.size, MtimeNs: f.mtimeNs, Sha256: sum}
}

// run scans and hashes until ctx ends.
func (m *modelFiles) run(ctx context.Context) {
	t := time.NewTicker(rescanEvery)
	defer t.Stop()
	for {
		m.pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// pass scans the model directories and hashes each file that has no hash.
// The report changes after each hash, so a status shows the progress.
func (m *modelFiles) pass(ctx context.Context) {
	m.load()
	// skip has the files that changed in each hash of this pass.
	skip := map[string]bool{}
	for ctx.Err() == nil {
		items := m.scan()
		next, ok := m.publish(items, skip)
		if !ok {
			m.save(items)
			return
		}
		if !m.hashOne(ctx, next) {
			skip[next.path] = true
		}
	}
}

// hashOne hashes a file and keeps the result. A file that changed while
// the host hashed it is hashed again. It is false when the file did not
// stop to change.
func (m *modelFiles) hashOne(ctx context.Context, f fileStat) bool {
	for range hashTries {
		start := time.Now()
		sum, err := m.hash(ctx, f.path)
		if ctx.Err() != nil {
			return true
		}
		after, serr := statFile(f.path)
		switch {
		case err != nil || serr != nil:
			e := hashEntry{Size: f.size, MtimeNs: f.mtimeNs, Err: fmt.Sprint(errors.Join(err, serr))}
			m.mu.Lock()
			m.failed[f.path] = e
			m.mu.Unlock()
			m.log.Warn("model file hash", "path", f.path, "err", e.Err)
			return true
		case !after.matches(hashEntry{Size: f.size, MtimeNs: f.mtimeNs}):
			m.log.Info("model file changed while hashed", "path", f.path)
			f = after
			continue
		}
		m.mu.Lock()
		m.known[f.path] = hashEntry{Size: f.size, MtimeNs: f.mtimeNs, Sha256: sum}
		m.mu.Unlock()
		m.log.Info("model file hashed", "path", f.path, "bytes", f.size, "ms", time.Since(start).Milliseconds())
		return true
	}
	// Still changing: the report keeps "hashing", and the next scan tries
	// again.
	return false
}

// publish makes the report of items from the known hashes. It gives the
// first file that has no hash and no error and is not in skip, if there
// is one.
func (m *modelFiles) publish(items []modelItem, skip map[string]bool) (fileStat, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var next fileStat
	missing := false
	report := make([]api.ModelFile, 0, len(items))
	for _, it := range items {
		mf := api.ModelFile{Dir: it.dir, Path: it.rel, Format: it.format, State: "hashed", Engines: it.engines}
		if mf.Engines == nil {
			mf.Engines = []string{}
		}
		var sums []string
		for _, f := range it.files {
			mf.Size += uint64(f.size)
			if e, ok := m.known[f.path]; ok && f.matches(e) {
				sums = append(sums, e.Sha256)
				continue
			}
			if e, ok := m.failed[f.path]; ok && f.matches(e) {
				mf.State, mf.Error = "error", ptr(e.Err)
				continue
			}
			if mf.State != "error" {
				mf.State = "hashing"
			}
			if !missing && !skip[f.path] {
				next, missing = f, true
			}
		}
		if mf.State == "hashed" {
			mf.Sha256 = ptr(itemSum(it, sums))
		}
		report = append(report, mf)
	}
	m.report = report
	return next, missing
}

// itemSum is the sha256 of an item. The sum of a directory is the sha256
// of the lines "<sha256>  <name>" of its files, sorted by name, as the
// output of sha256sum. The files are in that order.
func itemSum(it modelItem, sums []string) string {
	if it.format != formatSafetensors {
		return sums[0]
	}
	h := sha256.New()
	for i, f := range it.files {
		fmt.Fprintf(h, "%s  %s\n", sums[i], filepath.Base(f.path))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// scan lists the model files in the model directories: the directories of
// the files that the engines name, and the directories of the config.
func (m *modelFiles) scan() []modelItem {
	named, adapters := map[string][]string{}, map[string]bool{}
	var dirs []string
	for _, e := range m.engines {
		for _, p := range e.files(adapters) {
			if !slices.Contains(named[p], e.Model) {
				named[p] = append(named[p], e.Model)
			}
			if d := filepath.Dir(p); !slices.Contains(dirs, d) {
				dirs = append(dirs, d)
			}
		}
	}
	for _, d := range m.dirs {
		if a, err := filepath.Abs(d); err == nil && !slices.Contains(dirs, a) {
			dirs = append(dirs, a)
		}
	}
	var items []modelItem
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, de := range entries {
			p := filepath.Join(dir, de.Name())
			// Stat follows a symbolic link to a file or a directory.
			fi, err := os.Stat(p)
			if err != nil {
				continue
			}
			it := modelItem{dir: dir, rel: de.Name(), engines: named[p]}
			switch {
			case fi.Mode().IsRegular() && strings.EqualFold(filepath.Ext(p), ".gguf"):
				it.format = formatGGUF
				if adapters[p] || ggufType(p) == "adapter" {
					it.format = formatAdapterGGUF
				}
				it.files = []fileStat{statOf(p, fi)}
			case fi.IsDir():
				if it.files = safetensorsDir(p); it.files == nil {
					continue
				}
				it.format = formatSafetensors
			default:
				continue
			}
			items = append(items, it)
		}
	}
	return items
}

// safetensorsDir gives the files of a directory with safetensors files
// (the weights, the config, and the tokenizer), sorted by name, or nil.
func safetensorsDir(dir string) []fileStat {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var files []fileStat
	weights := false
	for _, de := range entries {
		p := filepath.Join(dir, de.Name())
		fi, err := os.Stat(p)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		weights = weights || strings.EqualFold(filepath.Ext(p), ".safetensors")
		files = append(files, statOf(p, fi))
	}
	if !weights {
		return nil
	}
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	return files
}

// files gives the absolute paths of the model files that the command of
// the engine names: GGUF files, and directories with safetensors files.
// It adds the files after --lora to adapters.
func (e Engine) files(adapters map[string]bool) []string {
	var out []string
	if len(e.Command) < 2 {
		return nil
	}
	args := e.Command[1:]
	for i, a := range args {
		flag, v, eq := strings.Cut(a, "=")
		if !eq {
			flag, v = "", a
			if i > 0 {
				flag = args[i-1]
			}
		}
		if strings.HasPrefix(v, "-") || v == "" {
			continue
		}
		p, err := filepath.Abs(v)
		if err != nil {
			continue
		}
		if strings.EqualFold(filepath.Ext(p), ".gguf") {
			if flag == "--lora" || flag == "--lora-scaled" {
				adapters[p] = true
			}
			out = append(out, p)
			continue
		}
		if fi, err := os.Stat(p); err == nil && fi.IsDir() && safetensorsDir(p) != nil {
			out = append(out, p)
		}
	}
	return out
}

func statOf(p string, fi os.FileInfo) fileStat {
	return fileStat{path: p, size: fi.Size(), mtimeNs: fi.ModTime().UnixNano()}
}

func statFile(p string) (fileStat, error) {
	fi, err := os.Stat(p)
	if err != nil {
		return fileStat{}, err
	}
	return statOf(p, fi), nil
}

// sha256File hashes a file. It stops when ctx ends.
func sha256File(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 4<<20)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := f.Read(buf)
		h.Write(buf[:n])
		if err == io.EOF {
			return hex.EncodeToString(h.Sum(nil)), nil
		}
		if err != nil {
			return "", err
		}
	}
}

// hashCache is the cache file.
type hashCache struct {
	Files map[string]hashEntry `json:"files"`
}

// load reads the cache file one time.
func (m *modelFiles) load() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.loaded || m.cache == "" {
		return
	}
	m.loaded = true
	b, err := os.ReadFile(m.cache)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var c hashCache
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	if err != nil {
		// A bad cache costs only time: the host hashes again.
		m.log.Warn("model file cache", "file", m.cache, "err", err)
		return
	}
	for p, e := range c.Files {
		if e.Sha256 != "" {
			m.known[p] = e
		}
	}
}

// save writes the hashes of the files of items to the cache file. It
// replaces the file in one step, so a stop does not leave half a file.
func (m *modelFiles) save(items []modelItem) {
	if m.cache == "" {
		return
	}
	c := hashCache{Files: map[string]hashEntry{}}
	m.mu.Lock()
	for _, it := range items {
		for _, f := range it.files {
			if e, ok := m.known[f.path]; ok && f.matches(e) {
				c.Files[f.path] = e
			}
		}
	}
	m.mu.Unlock()
	b, err := json.MarshalIndent(c, "", " ")
	if err == nil {
		if old, rerr := os.ReadFile(m.cache); rerr == nil && string(old) == string(b) {
			return
		}
		tmp := m.cache + ".tmp"
		if err = os.WriteFile(tmp, b, 0o600); err == nil {
			err = os.Rename(tmp, m.cache)
		}
	}
	if err != nil {
		m.log.Warn("model file cache", "file", m.cache, "err", err)
	}
}

// GGUF value types (the GGUF specification of ggml).
const (
	ggufString = 8
	ggufArray  = 9
)

// ggufSizes are the sizes of the fixed-size GGUF value types.
var ggufSizes = map[uint32]int64{0: 1, 1: 1, 2: 2, 3: 2, 4: 4, 5: 4, 6: 4, 7: 1, 10: 8, 11: 8, 12: 8}

// ggufType gives the value of general.type in the header of a GGUF file:
// "adapter" for a LoRA adapter, or "" when it is not there.
func ggufType(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	// general.type is one of the first keys; the reader does not read the
	// large arrays of the tokenizer to the end.
	r := bufio.NewReader(io.LimitReader(f, 1<<20))
	var hdr struct {
		Magic       [4]byte
		Version     uint32
		Tensors, KV uint64
	}
	if binary.Read(r, binary.LittleEndian, &hdr) != nil || string(hdr.Magic[:]) != "GGUF" || hdr.Version < 2 {
		return ""
	}
	for range min(hdr.KV, 64) {
		key, ok := ggufText(r)
		var typ uint32
		if !ok || binary.Read(r, binary.LittleEndian, &typ) != nil {
			return ""
		}
		if key == "general.type" && typ == ggufString {
			v, _ := ggufText(r)
			return v
		}
		if !ggufSkip(r, typ) {
			return ""
		}
	}
	return ""
}

func ggufText(r *bufio.Reader) (string, bool) {
	var n uint64
	if binary.Read(r, binary.LittleEndian, &n) != nil || n > 1<<16 {
		return "", false
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", false
	}
	return string(b), true
}

func ggufSkip(r *bufio.Reader, typ uint32) bool {
	if n, ok := ggufSizes[typ]; ok {
		_, err := r.Discard(int(n))
		return err == nil
	}
	switch typ {
	case ggufString:
		_, ok := ggufText(r)
		return ok
	case ggufArray:
		var et uint32
		var n uint64
		if binary.Read(r, binary.LittleEndian, &et) != nil || binary.Read(r, binary.LittleEndian, &n) != nil {
			return false
		}
		for range n {
			if !ggufSkip(r, et) {
				return false
			}
		}
		return true
	}
	return false
}

package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/inference/api"
)

// ModelFileSource gives the parts of a model file from the artifacts of
// the installation. The client of InferenceReleaseService is one.
type ModelFileSource interface {
	GetModelFile(ctx context.Context, req api.HostModelFileRequest) (api.HostModelFileResponse, error)
}

// partSize is the size of one part of a download (get-model-file). A test
// makes it small.
var partSize = 8 << 20

// download is a model file that the host gets now. h.mu protects it.
type download struct {
	file api.LoadFile
	path string
	done uint64
	// engines start when the download ends.
	engines []int
}

func (d *download) statusLocked(engines []Engine) api.Download {
	out := api.Download{Artifact: d.file.Artifact, Sha256: d.file.Sha256, Path: d.path, Done: d.done, Total: d.file.Size, Models: []string{}}
	for _, i := range d.engines {
		out.Models = append(out.Models, engines[i].Model)
	}
	return out
}

// checkLoadFile checks the form of the file of a load.
func checkLoadFile(f api.LoadFile) error {
	if f.Artifact == "" || f.Size == 0 {
		return rpc.Invalid("file needs artifact and size")
	}
	if len(f.Sha256) != 64 || strings.Trim(f.Sha256, "0123456789abcdef") != "" {
		return rpc.Invalid("file.sha256 must be 64 lowercase hex digits")
	}
	return nil
}

// modelFile gives the absolute path of the model file of the engine: File,
// else the file after -m or --model in Command, else "".
func (e Engine) modelFile() string {
	abs := func(p string) string {
		a, err := filepath.Abs(p)
		if err != nil {
			return ""
		}
		return a
	}
	if e.File != "" {
		return abs(e.File)
	}
	if len(e.Command) < 2 {
		return ""
	}
	args := e.Command[1:]
	for k, a := range args {
		if flag, v, ok := strings.Cut(a, "="); ok && (flag == "-m" || flag == "--model") && v != "" {
			return abs(v)
		}
		if (a == "-m" || a == "--model") && k+1 < len(args) {
			return abs(args[k+1])
		}
	}
	return ""
}

// downloadOfLocked gives the download that engine i waits for, or nil.
// h.mu is held.
func (h *Host) downloadOfLocked(i int) *download {
	for _, d := range h.downloads {
		if slices.Contains(d.engines, i) {
			return d
		}
	}
	return nil
}

// fileLocked checks the model file of a load of engine i. It gives nil
// when the file is on the disk, else the download that gets it: the one
// that runs for the same file, or a new one that joinLocked starts. h.mu
// is held.
func (h *Host) fileLocked(i int, f api.LoadFile) (*download, error) {
	path := h.engines[i].modelFile()
	if path == "" {
		return nil, rpc.Invalid("the engine of %s names no model file: give it file in the configuration of the host", h.engines[i].Model)
	}
	if d := h.downloads[path]; d != nil {
		if d.file != f {
			return nil, rpc.Invalid("the host gets a different file to %s now (%s)", path, d.file.Sha256)
		}
		return d, nil
	}
	fi, err := os.Stat(path)
	switch {
	case err == nil:
		// The file of the owner of the host stays: a load does not replace it.
		if uint64(fi.Size()) != f.Size {
			return nil, rpc.Invalid("%s is on the disk with %d bytes, and the load names %d bytes", path, fi.Size(), f.Size)
		}
		if sum, ok := h.files.hashOf(path); ok && sum != f.Sha256 {
			return nil, rpc.Invalid("%s is on the disk with sha256 %s, and the load names %s", path, sum, f.Sha256)
		}
		return nil, nil
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	if h.cfg.Artifacts == nil {
		return nil, rpc.Unavailable("no_source: %s is not on the disk, and the host has no connection to Magi to get it", path)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	free, err := h.diskFree(dir)
	if err != nil {
		return nil, fmt.Errorf("free disk of %s: %w", dir, err)
	}
	// The downloads that run take their part of the disk too.
	need := f.Size + uint64(h.cfg.MinFreeDiskMiB)<<20
	for _, d := range h.downloads {
		need += d.file.Size - d.done
	}
	if free < need {
		return nil, rpc.Unavailable("no_disk: %s needs %d MiB, and %s has %d MiB free; the host keeps %d MiB free (min_free_disk_mib)",
			path, f.Size>>20, dir, free>>20, h.cfg.MinFreeDiskMiB)
	}
	return &download{file: f, path: path}, nil
}

// joinLocked adds engine i to the engines that start after download d, and
// starts d when it is new. h.mu is held.
func (h *Host) joinLocked(d *download, i int) {
	if !slices.Contains(d.engines, i) {
		d.engines = append(d.engines, i)
	}
	if h.downloads[d.path] == d {
		return
	}
	h.downloads[d.path] = d
	h.log.Info("model file download", "path", d.path, "artifact", d.file.Artifact, "bytes", d.file.Size)
	h.fetchings.Add(1)
	go func() {
		defer h.fetchings.Done()
		start := time.Now()
		err := h.fetch(h.life, d)
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.downloads, d.path)
		if err != nil {
			h.log.Warn("model file download", "path", d.path, "err", err)
		} else {
			h.log.Info("model file downloaded", "path", d.path, "ms", time.Since(start).Milliseconds())
			h.files.remember(d.path, d.file.Sha256)
		}
		for _, j := range d.engines {
			sl := h.slots[j]
			switch {
			case err != nil:
				sl.reason, sl.failed, sl.held = "download of "+d.path+": "+err.Error(), h.now(), false
			case j != 0 && !sl.held:
				// The host stopped the engine while it waited.
			case h.busy != "":
				sl.reason = "machine busy: " + h.busy
			default:
				if perr := h.placeLocked(j); perr != nil {
					sl.reason, sl.held = perr.Error(), false
					continue
				}
				// The hold counts from the end of the download.
				h.touchLocked(j)
			}
		}
	}()
}

// fetch gets the file of d in parts into a temporary file in the
// directory of the file, checks the size and the sha256, and renames it
// into place. On an error, the temporary file is gone.
func (h *Host) fetch(ctx context.Context, d *download) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(d.path), "."+filepath.Base(d.path)+".part-*")
	if err != nil {
		return err
	}
	defer func() {
		tmp.Close()
		if err != nil {
			os.Remove(tmp.Name())
		}
	}()
	sum := sha256.New()
	var off uint64
	for off < d.file.Size {
		n := min(uint64(partSize), d.file.Size-off)
		res, err := h.cfg.Artifacts.GetModelFile(ctx, api.HostModelFileRequest{Artifact: d.file.Artifact, Offset: off, Length: &n})
		if err != nil {
			return fmt.Errorf("the part at byte %d: %w", off, err)
		}
		if res.Size != d.file.Size {
			return fmt.Errorf("the artifact has %d bytes, and the load names %d bytes", res.Size, d.file.Size)
		}
		if len(res.Body) == 0 || uint64(len(res.Body)) > n {
			return fmt.Errorf("the part at byte %d has %d bytes", off, len(res.Body))
		}
		if _, err := tmp.Write(res.Body); err != nil {
			return err
		}
		sum.Write(res.Body)
		off += uint64(len(res.Body))
		h.mu.Lock()
		d.done = off
		h.mu.Unlock()
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != d.file.Sha256 {
		return fmt.Errorf("the file has sha256 %s, and the load names %s; the host deleted it", got, d.file.Sha256)
	}
	return os.Rename(tmp.Name(), d.path)
}

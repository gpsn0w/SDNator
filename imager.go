package main

// Rescue imaging (ddrescue-style). Pass 1 copies in 1 MiB chunks and skips
// anything that errors, jumping further after consecutive failures so a dying
// card spends little time in its bad zone. Pass 2 returns to the skipped
// regions and scrapes them in 64 KiB blocks, then single sectors, with
// retries. Unreadable sectors stay zero and are listed in a JSON map file,
// which also makes the job resumable.

import (
	"encoding/json"
	"os"
	"sort"
	"time"
)

const (
	imgChunk   = 1 << 20
	imgMaxSkip = 64 << 20
)

type ImageState struct {
	Version int        `json:"version"`
	Source  string     `json:"source"`
	Size    int64      `json:"size"`
	Phase   int        `json:"phase"` // 1, 2, 3 = done
	Pos     int64      `json:"pos"`
	Pending [][2]int64 `json:"pending"`
	Bad     [][2]int64 `json:"bad"`
}

type ImgProgress struct {
	Done, Total, Bad int64
	Phase            string
}

type Imager struct {
	r        *Reader
	path     string
	mapPath  string
	retries  int
	progress func(ImgProgress)
	St       ImageState
	lastSave time.Time
}

func NewImager(r *Reader, path string, retries int, progress func(ImgProgress)) *Imager {
	if progress == nil {
		progress = func(ImgProgress) {}
	}
	return &Imager{r: r, path: path, mapPath: path + ".map.json", retries: retries, progress: progress,
		St: ImageState{Version: 1, Source: r.Path, Size: r.Size, Phase: 1}}
}

func mergeRanges(rs [][2]int64) [][2]int64 {
	sort.Slice(rs, func(i, j int) bool { return rs[i][0] < rs[j][0] })
	var out [][2]int64
	for _, r := range rs {
		if k := len(out); k > 0 && out[k-1][0]+out[k-1][1] >= r[0] {
			end := max(out[k-1][0]+out[k-1][1], r[0]+r[1])
			out[k-1][1] = end - out[k-1][0]
		} else {
			out = append(out, r)
		}
	}
	return out
}

func sumRanges(rs [][2]int64) (n int64) {
	for _, r := range rs {
		n += r[1]
	}
	return
}

// Load resumes an earlier, interrupted run of the same source.
func (im *Imager) Load() bool {
	b, err := os.ReadFile(im.mapPath)
	if err != nil {
		return false
	}
	if _, err := os.Stat(im.path); err != nil {
		return false
	}
	var st ImageState
	if json.Unmarshal(b, &st) != nil || st.Size != im.r.Size {
		return false
	}
	im.St = st
	return true
}

func (im *Imager) save(force bool) {
	if !force && time.Since(im.lastSave) < 3*time.Second {
		return
	}
	im.lastSave = time.Now()
	b, _ := json.Marshal(im.St)
	tmp := im.mapPath + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		os.Rename(tmp, im.mapPath)
	}
}

func (im *Imager) Run(fast bool, stop func() bool) error {
	f, err := os.OpenFile(im.path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Truncate(im.r.Size); err != nil {
		return err
	}
	defer im.save(true)
	st := &im.St
	if st.Phase == 1 {
		pos := st.Pos
		skip := int64(imgChunk)
		for pos < im.r.Size {
			if stop() {
				return nil
			}
			n := min(int64(imgChunk), im.r.Size-pos)
			data, err := im.r.ReadRaw(pos, int(n))
			if err == nil && int64(len(data)) == n {
				if _, err := f.WriteAt(data, pos); err != nil {
					return err
				}
				pos += n
				skip = imgChunk
			} else {
				jump := min(skip, im.r.Size-pos)
				st.Pending = append(st.Pending, [2]int64{pos, jump})
				pos += jump
				skip = min(skip*2, imgMaxSkip)
			}
			st.Pos = pos
			im.progress(ImgProgress{pos, im.r.Size, sumRanges(st.Pending), T("Pass 1/2 · fast copy")})
			im.save(false)
		}
		st.Phase = 2
		st.Pending = mergeRanges(st.Pending)
		im.save(true)
	}
	if st.Phase == 2 {
		if fast {
			st.Bad = mergeRanges(append(st.Bad, st.Pending...))
			st.Pending = nil
		}
		total := sumRanges(st.Pending)
		var done int64
		for len(st.Pending) > 0 {
			o, l := st.Pending[0][0], st.Pending[0][1]
			pos, end := o, o+l
			blk := int64(64 << 10)
			for pos < end {
				if stop() {
					return nil
				}
				n := min(blk, end-pos)
				var data []byte
				for try := 0; try <= im.retries; try++ {
					d, err := im.r.ReadRaw(pos, int(n))
					if err == nil && int64(len(d)) == n {
						data = d
						break
					}
					if n > Sector {
						break
					}
				}
				switch {
				case data != nil:
					if _, err := f.WriteAt(data, pos); err != nil {
						return err
					}
					pos += n
					done += n
					blk = 64 << 10
				case n > Sector:
					blk = Sector
					continue
				default:
					st.Bad = append(st.Bad, [2]int64{pos, n})
					pos += n
					done += n
				}
				st.Pending[0] = [2]int64{pos, end - pos}
				im.progress(ImgProgress{done, max(total, 1), sumRanges(st.Bad), T("Pass 2/2 · scraping bad areas")})
				im.save(false)
			}
			st.Pending = st.Pending[1:]
			st.Bad = mergeRanges(st.Bad)
		}
		st.Phase = 3
	}
	return nil
}

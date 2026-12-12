package vfs

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Vaib215/cute-apps/cute-disk/internal/crypt"
	"github.com/Vaib215/cute-apps/cute-disk/internal/fsapi"
)

const maxNameLen = 255

const permBits = os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky

func validName(name string) bool {
	return name != "" && name != "." && name != ".." && len(name) <= maxNameLen &&
		!strings.ContainsAny(name, "/\x00")
}

func (f *FS) attrLocked(in *inode) fsapi.Attr {
	a := fsapi.Attr{
		Ino:    in.ino,
		Mode:   in.mode,
		Size:   in.size,
		Nlink:  1,
		Mtime:  time.Unix(0, in.mtime),
		Ctime:  time.Unix(0, in.ctime),
		Atime:  time.Unix(0, in.atime),
		Target: in.target,
	}
	if in.isDir() {
		a.Size = 0
		a.Nlink = uint32(2 + in.nsubdirs)
	}
	return a
}

// getLocked returns a live inode. Caller holds mu.
func (f *FS) getLocked(ino fsapi.Ino) (*inode, error) {
	if f.closed {
		return nil, ErrClosed
	}
	in := f.inodes[ino]
	if in == nil {
		return nil, os.ErrNotExist
	}
	return in, nil
}

func (f *FS) dirLocked(ino fsapi.Ino) (*inode, error) {
	in, err := f.getLocked(ino)
	if err != nil {
		return nil, err
	}
	if !in.isDir() {
		return nil, errNotDir
	}
	return in, nil
}

func (f *FS) GetAttr(ino fsapi.Ino) (fsapi.Attr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	in, err := f.getLocked(ino)
	if err != nil {
		return fsapi.Attr{}, err
	}
	return f.attrLocked(in), nil
}

func (f *FS) Lookup(parent fsapi.Ino, name string) (fsapi.Attr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, err := f.dirLocked(parent)
	if err != nil {
		return fsapi.Attr{}, err
	}
	var c *inode
	switch name {
	case ".":
		c = p
	case "..":
		c = f.inodes[p.parent]
	default:
		c = p.children[name]
	}
	if c == nil {
		return fsapi.Attr{}, os.ErrNotExist
	}
	return f.attrLocked(c), nil
}

func (f *FS) ReadDir(dir fsapi.Ino) ([]fsapi.DirEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, err := f.dirLocked(dir)
	if err != nil {
		return nil, err
	}
	if d.sorted == nil {
		d.sorted = make([]string, 0, len(d.children))
		for n := range d.children {
			d.sorted = append(d.sorted, n)
		}
		slices.Sort(d.sorted)
	}
	out := make([]fsapi.DirEntry, len(d.sorted))
	for i, n := range d.sorted {
		out[i] = fsapi.DirEntry{Name: n, Attr: f.attrLocked(d.children[n])}
	}
	return out, nil
}

func (f *FS) Create(parent fsapi.Ino, name string, mode os.FileMode) (fsapi.Attr, error) {
	return f.mknod(parent, name, mode&permBits, "")
}

func (f *FS) Mkdir(parent fsapi.Ino, name string, mode os.FileMode) (fsapi.Attr, error) {
	return f.mknod(parent, name, os.ModeDir|mode&permBits, "")
}

func (f *FS) Symlink(parent fsapi.Ino, name, target string) (fsapi.Attr, error) {
	if target == "" || strings.IndexByte(target, 0) >= 0 {
		return fsapi.Attr{}, errInval
	}
	return f.mknod(parent, name, os.ModeSymlink|0o777, target)
}

func (f *FS) mknod(parent fsapi.Ino, name string, mode os.FileMode, target string) (fsapi.Attr, error) {
	if !validName(name) {
		return fsapi.Attr{}, errInval
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	p, err := f.dirLocked(parent)
	if err != nil {
		return fsapi.Attr{}, err
	}
	if p.children[name] != nil {
		return fsapi.Attr{}, os.ErrExist
	}
	now := time.Now().UnixNano()
	in := &inode{ino: f.nextIno, parent: p.ino, name: name, mode: mode, mtime: now, ctime: now, atime: now, target: target}
	if mode&os.ModeSymlink != 0 {
		in.size = int64(len(target))
	}
	w := f.begin()
	w.do(f.st.insInode, int64(in.ino), int64(p.ino), name, uint32(mode), in.size, now, now, now, target)
	w.do(f.st.setMeta, "next_ino", strconv.FormatUint(uint64(in.ino+1), 10))
	oldM, oldC := p.mtime, p.ctime
	p.mtime, p.ctime = now, now
	f.writeAttrs(w, p)
	if err := w.commit(); err != nil {
		p.mtime, p.ctime = oldM, oldC
		return fsapi.Attr{}, eio(err)
	}
	f.nextIno++
	switch {
	case in.isDir():
		in.children = map[string]*inode{}
		p.nsubdirs++
	case in.mode.IsRegular():
		in.blocks = map[int64]*block{}
	}
	f.inodes[in.ino] = in
	p.children[name] = in
	p.sorted = nil
	f.changeSeq++
	return f.attrLocked(in), nil
}

// unlinkTx adds the deletion of victim (a file, symlink or empty directory) to w
// and returns the refcount plan for its chunks. Caller holds mu.
func (f *FS) unlinkTx(w *wtx, victim *inode) *refEffects {
	deltas := map[crypt.ID]int64{}
	for _, b := range victim.blocks {
		if b.hasChunk {
			deltas[b.chunk]--
		}
	}
	eff := f.planRefs(deltas)
	w.do(f.st.delInode, int64(victim.ino))
	if victim.blocks != nil {
		w.do(f.st.delBlocksIno, int64(victim.ino))
	}
	f.execRefs(w, eff)
	return eff
}

// unlinkApply updates memory after unlinkTx committed. Caller holds mu.
func (f *FS) unlinkApply(victim *inode, eff *refEffects) {
	p := f.inodes[victim.parent]
	if p != nil && p.children[victim.name] == victim {
		delete(p.children, victim.name)
		p.sorted = nil
		if victim.isDir() {
			p.nsubdirs--
		}
	}
	delete(f.inodes, victim.ino)
	victim.deleted = true
	for _, b := range victim.blocks {
		delete(f.dirty, b)
	}
	if victim.metaDirty {
		delete(f.metaDirty, victim)
		victim.metaDirty = false
	}
	if victim.mode.IsRegular() {
		f.usedBytes -= victim.size
	}
	f.applyRefs(eff)
}

// dropStaging deletes the staging files of a removed inode. It takes dataMu, so it
// waits for writers that started before the removal.
func (f *FS) dropStaging(victim *inode) {
	if victim.blocks == nil {
		return
	}
	victim.dataMu.Lock()
	defer victim.dataMu.Unlock()
	f.mu.Lock()
	idxs := make([]int64, 0, len(victim.blocks))
	for idx := range victim.blocks {
		idxs = append(idxs, idx)
	}
	f.mu.Unlock()
	for _, idx := range idxs {
		os.Remove(f.stagingPath(victim.ino, idx))
		os.Remove(f.sidecarPath(victim.ino, idx))
	}
}

func (f *FS) Remove(parent fsapi.Ino, name string) error {
	if name == "." || name == ".." {
		return errInval
	}
	f.mu.Lock()
	p, err := f.dirLocked(parent)
	if err != nil {
		f.mu.Unlock()
		return err
	}
	c := p.children[name]
	if c == nil {
		f.mu.Unlock()
		return os.ErrNotExist
	}
	if c.isDir() && len(c.children) > 0 {
		f.mu.Unlock()
		return errNotEmpty
	}
	now := time.Now().UnixNano()
	w := f.begin()
	eff := f.unlinkTx(w, c)
	oldM, oldC := p.mtime, p.ctime
	p.mtime, p.ctime = now, now
	f.writeAttrs(w, p)
	if err := w.commit(); err != nil {
		p.mtime, p.ctime = oldM, oldC
		f.mu.Unlock()
		return eio(err)
	}
	f.unlinkApply(c, eff)
	f.changeSeq++
	f.mu.Unlock()
	f.dropStaging(c)
	return nil
}

func (f *FS) Rename(oldParent fsapi.Ino, oldName string, newParent fsapi.Ino, newName string) error {
	if oldName == "." || oldName == ".." || !validName(newName) {
		return errInval
	}
	f.mu.Lock()
	op, err := f.dirLocked(oldParent)
	if err != nil {
		f.mu.Unlock()
		return err
	}
	np, err := f.dirLocked(newParent)
	if err != nil {
		f.mu.Unlock()
		return err
	}
	src := op.children[oldName]
	if src == nil {
		f.mu.Unlock()
		return os.ErrNotExist
	}
	dst := np.children[newName]
	if dst == src {
		f.mu.Unlock()
		return nil
	}
	if src.isDir() {
		// newParent must not be src or inside it.
		for a := np; ; a = f.inodes[a.parent] {
			if a == src {
				f.mu.Unlock()
				return errInval
			}
			if a == nil || a.ino == fsapi.RootIno {
				break
			}
		}
	}
	if dst != nil {
		switch {
		case src.isDir() && !dst.isDir():
			f.mu.Unlock()
			return errNotDir
		case !src.isDir() && dst.isDir():
			f.mu.Unlock()
			return errIsDir
		case dst.isDir() && len(dst.children) > 0:
			f.mu.Unlock()
			return errNotEmpty
		}
	}
	now := time.Now().UnixNano()
	w := f.begin()
	var eff *refEffects
	if dst != nil {
		eff = f.unlinkTx(w, dst)
	}
	w.do(f.st.updName, int64(np.ino), newName, now, int64(src.ino))
	saved := [][2]int64{{op.mtime, op.ctime}, {np.mtime, np.ctime}}
	op.mtime, op.ctime, np.mtime, np.ctime = now, now, now, now
	f.writeAttrs(w, op)
	if np != op {
		f.writeAttrs(w, np)
	}
	if err := w.commit(); err != nil {
		op.mtime, op.ctime = saved[0][0], saved[0][1]
		np.mtime, np.ctime = saved[1][0], saved[1][1]
		f.mu.Unlock()
		return eio(err)
	}
	if dst != nil {
		f.unlinkApply(dst, eff)
	}
	delete(op.children, oldName)
	op.sorted = nil
	np.children[newName] = src
	np.sorted = nil
	if src.isDir() && op != np {
		op.nsubdirs--
		np.nsubdirs++
	}
	src.parent, src.name, src.ctime = np.ino, newName, now
	f.changeSeq++
	f.mu.Unlock()
	if dst != nil {
		f.dropStaging(dst)
	}
	return nil
}

func (f *FS) Path(ino fsapi.Ino) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	in, err := f.getLocked(ino)
	if err != nil {
		return nil, err
	}
	var parts []string
	for in.ino != fsapi.RootIno {
		parts = append(parts, in.name)
		in = f.inodes[in.parent]
		if in == nil || len(parts) > 1<<16 {
			return nil, os.ErrNotExist
		}
	}
	slices.Reverse(parts)
	return parts, nil
}

func (f *FS) StatFS() (fsapi.FSStat, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return fsapi.FSStat{}, ErrClosed
	}
	used := uint64(max(f.usedBytes, 0))
	files := uint64(len(f.inodes))
	return fsapi.FSStat{
		TotalBytes: virtualCapacity,
		FreeBytes:  virtualCapacity - min(used, virtualCapacity),
		TotalFiles: virtualInodes,
		FreeFiles:  virtualInodes - min(files, virtualInodes),
	}, nil
}

// SetAttr changes mode, size and times. A size change on a file takes the inode's
// data lock (see truncate in data.go).
func (f *FS) SetAttr(ino fsapi.Ino, s fsapi.SetAttr) (fsapi.Attr, error) {
	f.mu.Lock()
	in, err := f.getLocked(ino)
	if err != nil {
		f.mu.Unlock()
		return fsapi.Attr{}, err
	}
	if s.Size != nil {
		switch {
		case in.isDir():
			f.mu.Unlock()
			return fsapi.Attr{}, errIsDir
		case !in.mode.IsRegular():
			f.mu.Unlock()
			return fsapi.Attr{}, errInval
		case *s.Size < 0:
			f.mu.Unlock()
			return fsapi.Attr{}, errInval
		}
	}
	f.mu.Unlock()
	if s.Size != nil {
		in.dataMu.Lock()
		defer in.dataMu.Unlock()
		return f.truncate(in, *s.Size, s)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if in.deleted {
		return fsapi.Attr{}, os.ErrNotExist
	}
	sMode, sM, sC, sA := in.mode, in.mtime, in.ctime, in.atime
	f.applySetAttr(in, s, time.Now().UnixNano())
	w := f.begin()
	f.writeAttrs(w, in)
	if err := w.commit(); err != nil {
		in.mode, in.mtime, in.ctime, in.atime = sMode, sM, sC, sA
		return fsapi.Attr{}, eio(err)
	}
	f.clearMetaDirty(in)
	f.changeSeq++
	return f.attrLocked(in), nil
}

func (f *FS) applySetAttr(in *inode, s fsapi.SetAttr, now int64) {
	if s.Mode != nil {
		in.mode = in.mode&^permBits | *s.Mode&permBits
	}
	if s.Mtime != nil {
		in.mtime = s.Mtime.UnixNano()
	}
	if s.Atime != nil {
		in.atime = s.Atime.UnixNano()
	}
	in.ctime = now
}

func (f *FS) clearMetaDirty(in *inode) {
	if in.metaDirty {
		in.metaDirty = false
		delete(f.metaDirty, in)
	}
}

package bundle

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"os"
	"syscall"

	win "golang.org/x/sys/windows"
)

// A cached application may still be open without delete sharing. Under
// the publication lease, leave an identical distribution in place.
// Compare the freshly verified stage, not a potentially stale manifest.
// Anything we cannot verify takes the normal transactional replace path.
func sameBundle(ctx context.Context, stage, dest string) bool {
	a, err := os.OpenRoot(stage)
	if err != nil {
		return false
	}
	defer a.Close()
	b, err := os.OpenRoot(dest)
	if err != nil {
		return false
	}
	defer b.Close()
	var buffers [2][32 << 10]byte
	return sameDirectory(ctx, a, b, &buffers)
}

func sameDirectory(ctx context.Context, a, b *os.Root, buffers *[2][32 << 10]byte) bool {
	left, err := fs.ReadDir(a.FS(), ".")
	if err != nil {
		return false
	}
	right, err := fs.ReadDir(b.FS(), ".")
	if err != nil || len(left) != len(right) {
		return false
	}
	for j, item := range left {
		other := right[j]
		if ctx.Err() != nil || item.Name() != other.Name() || item.IsDir() != other.IsDir() ||
			!ordinaryEntry(item) || !ordinaryEntry(other) {
			return false
		}
		name := item.Name()
		if item.IsDir() {
			sub, err := a.OpenRoot(name)
			if err != nil {
				return false
			}
			old, err := b.OpenRoot(name)
			if err != nil {
				sub.Close()
				return false
			}
			equal := sameDirectory(ctx, sub, old, buffers)
			old.Close()
			sub.Close()
			if !equal {
				return false
			}
		} else if !sameContents(ctx, a, b, name, buffers) {
			return false
		}
	}
	return true
}

func ordinaryEntry(e fs.DirEntry) bool {
	info, err := e.Info()
	if err != nil || (!info.IsDir() && !info.Mode().IsRegular()) {
		return false
	}
	data, ok := info.Sys().(*syscall.Win32FileAttributeData)
	const reject = win.FILE_ATTRIBUTE_REPARSE_POINT | win.FILE_ATTRIBUTE_READONLY | win.FILE_ATTRIBUTE_HIDDEN | win.FILE_ATTRIBUTE_SYSTEM
	return ok && data.FileAttributes&reject == 0
}

func sameContents(ctx context.Context, a, b *os.Root, name string, buffers *[2][32 << 10]byte) bool {
	x, err := a.Open(name)
	if err != nil {
		return false
	}
	defer x.Close()
	y, err := b.Open(name)
	if err != nil {
		return false
	}
	defer y.Close()
	var info win.ByHandleFileInformation
	if win.GetFileInformationByHandle(win.Handle(y.Fd()), &info) != nil || info.NumberOfLinks != 1 ||
		info.FileAttributes&win.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false
	}
	for ctx.Err() == nil {
		n, ex := io.ReadFull(x, buffers[0][:])
		m, ey := io.ReadFull(y, buffers[1][:])
		if n != m || !bytes.Equal(buffers[0][:n], buffers[1][:m]) {
			return false
		}
		if ex != nil || ey != nil {
			return ex == ey && (ex == io.EOF || ex == io.ErrUnexpectedEOF)
		}
	}
	return false
}

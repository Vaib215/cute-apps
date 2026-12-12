package nfsfs

import (
	"errors"
	"io"
	"os"
	"syscall"

	nfs "github.com/willscott/go-nfs"
)

// errno maps a backend error (possibly wrapped, per the fsapi contract) to the one
// errno it means. Unknown errors become EIO.
func errno(err error) syscall.Errno {
	var e syscall.Errno
	switch {
	case err == nil:
		return 0
	case errors.As(err, &e): // first: ENOTEMPTY also "Is" os.ErrExist
		return e
	case errors.Is(err, os.ErrNotExist):
		return syscall.ENOENT
	case errors.Is(err, os.ErrExist):
		return syscall.EEXIST
	case errors.Is(err, os.ErrPermission):
		return syscall.EACCES
	case errors.Is(err, os.ErrInvalid):
		return syscall.EINVAL
	}
	return syscall.EIO
}

// pathErr normalises err into an *os.PathError carrying a bare errno. go-nfs tests
// errors with os.IsNotExist / os.IsPermission, which only look through
// *os.PathError, not through fmt.Errorf("%w") chains, so a wrapped
// os.ErrNotExist from the backend would otherwise turn into NFS3ERR_IO.
func pathErr(op, path string, err error) error {
	if err == nil {
		return nil
	}
	if err == io.EOF {
		return err
	}
	return &os.PathError{Op: op, Path: "/" + path, Err: errno(err)}
}

// nfsStatus maps an error to the NFSv3 status code it should produce.
func nfsStatus(err error) nfs.NFSStatus {
	switch errno(err) {
	case 0:
		return nfs.NFSStatusOk
	case syscall.ENOENT:
		return nfs.NFSStatusNoEnt
	case syscall.EEXIST:
		return nfs.NFSStatusExist
	case syscall.EACCES:
		return nfs.NFSStatusAccess
	case syscall.EPERM:
		return nfs.NFSStatusPerm
	case syscall.EINVAL:
		return nfs.NFSStatusInval
	case syscall.ENOTEMPTY:
		return nfs.NFSStatusNotEmpty
	case syscall.ENOTDIR:
		return nfs.NFSStatusNotDir
	case syscall.EISDIR:
		return nfs.NFSStatusIsDir
	case syscall.ENOSPC:
		return nfs.NFSStatusNoSPC
	case syscall.EDQUOT:
		return nfs.NFSStatusDQuot
	case syscall.EFBIG:
		return nfs.NFSStatusFBig
	case syscall.EROFS:
		return nfs.NFSStatusROFS
	case syscall.ENAMETOOLONG:
		return nfs.NFSStatusNameTooLong
	case syscall.ESTALE:
		return nfs.NFSStatusStale
	case syscall.ENOTSUP:
		return nfs.NFSStatusNotSupp
	}
	return nfs.NFSStatusIO
}

// statusErr returns err as a bare *nfs.NFSStatusError. Used where go-nfs passes our
// error straight back to the client (SETATTR via billy.Change and File.Truncate):
// its error formatter only adds the mandatory wcc_data body when the error *is*
// an *NFSStatusError; any other error becomes an RPC-level SYSTEM_ERR, which the
// macOS client reports as EIO.
func statusErr(err error) error {
	if err == nil {
		return nil
	}
	var se *nfs.NFSStatusError
	if errors.As(err, &se) {
		return se
	}
	return &nfs.NFSStatusError{NFSStatus: nfsStatus(err), WrappedErr: err}
}

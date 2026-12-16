package nfs

import (
	"bytes"
	"context"
	"os"

	"github.com/go-git/go-billy/v5"
	"github.com/willscott/go-nfs-client/nfs/xdr"
)

const (
	createModeUnchecked = 0
	createModeGuarded   = 1
	createModeExclusive = 2
)

func onCreate(ctx context.Context, w *response, userHandle Handler) error {
	w.errorFmt = wccDataErrorFormatter
	obj := DirOpArg{}
	err := xdr.Read(w.req.Body, &obj)
	if err != nil {
		return &NFSStatusError{NFSStatusInval, err}
	}
	how, err := xdr.ReadUint32(w.req.Body)
	if err != nil {
		return &NFSStatusError{NFSStatusInval, err}
	}
	var attrs *SetFileAttributes
	// CloudWire patch (see docs/adr/0016): EXCLUSIVE CREATE per RFC 1813 §3.3.8.
	var verf [8]byte
	exclusive := false
	if how == createModeUnchecked || how == createModeGuarded {
		sattr, err := ReadSetFileAttributes(w.req.Body)
		if err != nil {
			return &NFSStatusError{NFSStatusInval, err}
		}
		attrs = sattr
	} else if how == createModeExclusive {
		// read createverf3
		if err := xdr.Read(w.req.Body, &verf); err != nil {
			return &NFSStatusError{NFSStatusInval, err}
		}
		// CloudWire patch (see docs/adr/0016): EXCLUSIVE carries no attributes;
		// the client follows up with SETATTR.
		exclusive = true
	} else {
		// invalid
		return &NFSStatusError{NFSStatusNotSupp, os.ErrInvalid}
	}

	fs, path, err := userHandle.FromHandle(obj.Handle)
	if err != nil {
		return &NFSStatusError{NFSStatusStale, err}
	}
	if !billy.CapabilityCheck(fs, billy.WriteCapability) {
		return &NFSStatusError{NFSStatusROFS, os.ErrPermission}
	}

	if len(string(obj.Filename)) > PathNameMax {
		return &NFSStatusError{NFSStatusNameTooLong, nil}
	}

	newFile := append(path, string(obj.Filename))
	newFilePath := fs.Join(newFile...)
	retransmit := false
	if s, err := fs.Stat(newFilePath); err == nil {
		if s.IsDir() {
			return &NFSStatusError{NFSStatusExist, nil}
		}
		if how == createModeGuarded {
			return &NFSStatusError{NFSStatusExist, os.ErrPermission}
		}
		// CloudWire patch (see docs/adr/0016): an existing file only answers an
		// EXCLUSIVE CREATE when it is the retransmission of our own create.
		if exclusive {
			if !exclusiveRetransmit(newFilePath, verf) {
				return &NFSStatusError{NFSStatusExist, os.ErrExist}
			}
			retransmit = true
		}
	} else {
		if s, err := fs.Stat(fs.Join(path...)); err != nil {
			return &NFSStatusError{NFSStatusAccess, err}
		} else if !s.IsDir() {
			return &NFSStatusError{NFSStatusNotDir, nil}
		}
	}

	// CloudWire patch (see docs/adr/0016): a retransmitted EXCLUSIVE CREATE must
	// not truncate the file again.
	if !retransmit {
		file, err := fs.Create(newFilePath)
		if err != nil {
			Log.Errorf("Error Creating: %v", err)
			return &NFSStatusError{NFSStatusAccess, err}
		}
		if err := file.Close(); err != nil {
			Log.Errorf("Error Creating: %v", err)
			return &NFSStatusError{NFSStatusAccess, err}
		}
		if exclusive {
			rememberExclusiveCreate(newFilePath, verf)
		}
	}

	fp := userHandle.ToHandle(fs, newFile)
	// CloudWire patch (see docs/adr/0016): EXCLUSIVE has no attributes to apply.
	if attrs != nil {
		changer := userHandle.Change(fs)
		if err := attrs.Apply(changer, fs, newFilePath); err != nil {
			Log.Errorf("Error applying attributes: %v\n", err)
			return &NFSStatusError{NFSStatusIO, err}
		}
	}

	writer := bytes.NewBuffer([]byte{})
	if err := xdr.Write(writer, uint32(NFSStatusOk)); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}

	// "handle follows"
	if err := xdr.Write(writer, uint32(1)); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	if err := xdr.Write(writer, fp); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	// CloudWire patch (see docs/adr/0016): stat by path; a retransmission has no file.
	if err := WritePostOpAttrs(writer, tryStat(fs, newFile)); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}

	// dir_wcc (we don't include pre_op_attr)
	if err := xdr.Write(writer, uint32(0)); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	if err := WritePostOpAttrs(writer, tryStat(fs, path)); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}

	if err := w.Write(writer.Bytes()); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	return nil
}

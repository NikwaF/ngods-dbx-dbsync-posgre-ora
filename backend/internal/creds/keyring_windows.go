//go:build windows

package creds

import (
	"errors"
	"syscall"
	"unsafe"
)

const (
	credTypeGeneric          = 1
	credPersistLocalMachine  = 2
	errorNotFound            = syscall.Errno(1168)
)

var (
	advapi32        = syscall.NewLazyDLL("advapi32.dll")
	procCredWriteW  = advapi32.NewProc("CredWriteW")
	procCredReadW   = advapi32.NewProc("CredReadW")
	procCredDeleteW = advapi32.NewProc("CredDeleteW")
	procCredFree    = advapi32.NewProc("CredFree")
)

type credentialW struct {
	Flags              uint32
	Type               uint32
	TargetName         *uint16
	Comment            *uint16
	LastWritten        syscall.Filetime
	CredentialBlobSize uint32
	CredentialBlob     *byte
	Persist            uint32
	AttributeCount     uint32
	Attributes         uintptr
	TargetAlias        *uint16
	UserName           *uint16
}

func setSecret(target, secret string) error {
	tPtr, err := syscall.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	uPtr, err := syscall.UTF16PtrFromString("dbsync-dbx")
	if err != nil {
		return err
	}
	blob := []byte(secret)
	var blobPtr *byte
	if len(blob) > 0 {
		blobPtr = &blob[0]
	}
	cred := credentialW{
		Type:               credTypeGeneric,
		TargetName:         tPtr,
		CredentialBlobSize: uint32(len(blob)),
		CredentialBlob:     blobPtr,
		Persist:            credPersistLocalMachine,
		UserName:           uPtr,
	}
	r1, _, callErr := procCredWriteW.Call(uintptr(unsafe.Pointer(&cred)), 0)
	if r1 == 0 {
		return callErr
	}
	return nil
}

func getSecret(target string) (string, bool, error) {
	tPtr, err := syscall.UTF16PtrFromString(target)
	if err != nil {
		return "", false, err
	}
	var pCred *credentialW
	r1, _, callErr := procCredReadW.Call(uintptr(unsafe.Pointer(tPtr)), credTypeGeneric, 0, uintptr(unsafe.Pointer(&pCred)))
	if r1 == 0 {
		if errors.Is(callErr, errorNotFound) {
			return "", false, nil
		}
		return "", false, callErr
	}
	defer procCredFree.Call(uintptr(unsafe.Pointer(pCred)))
	if pCred.CredentialBlobSize == 0 || pCred.CredentialBlob == nil {
		return "", true, nil
	}
	buf := unsafe.Slice(pCred.CredentialBlob, pCred.CredentialBlobSize)
	return string(buf), true, nil
}

func deleteSecret(target string) error {
	tPtr, err := syscall.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	r1, _, callErr := procCredDeleteW.Call(uintptr(unsafe.Pointer(tPtr)), credTypeGeneric, 0)
	if r1 == 0 {
		if errors.Is(callErr, errorNotFound) {
			return nil
		}
		return callErr
	}
	return nil
}

package testcoverage

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

var jsFinalPathName = syscall.NewLazyDLL("kernel32.dll").NewProc("GetFinalPathNameByHandleW")

// A mount-point reparse point (junction) needs no symlink privilege.
func createJSDirectoryLink(source, destination string) (err error) {
	source, err = filepath.Abs(source)
	if err != nil {
		return err
	}
	substitute := `\??\` + source
	if strings.HasPrefix(source, `\\`) {
		substitute = `\??\UNC\` + strings.TrimPrefix(source, `\\`)
	}
	sub, err := syscall.UTF16FromString(substitute)
	if err != nil {
		return err
	}
	printName, err := syscall.UTF16FromString(source)
	if err != nil {
		return err
	}
	buffer := make([]byte, 16+2*(len(sub)+len(printName)))
	binary.LittleEndian.PutUint32(buffer, 0xa0000003)
	binary.LittleEndian.PutUint16(buffer[4:], uint16(len(buffer)-8))
	binary.LittleEndian.PutUint16(buffer[10:], uint16(2*(len(sub)-1)))
	binary.LittleEndian.PutUint16(buffer[12:], uint16(2*len(sub)))
	binary.LittleEndian.PutUint16(buffer[14:], uint16(2*(len(printName)-1)))
	for i, u := range append(sub, printName...) {
		binary.LittleEndian.PutUint16(buffer[16+2*i:], u)
	}
	if err = os.Mkdir(destination, 0700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.Remove(destination))
		}
	}()
	name, err := syscall.UTF16PtrFromString(destination)
	if err != nil {
		return err
	}
	handle, err := syscall.CreateFile(name, syscall.GENERIC_WRITE, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE, nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_OPEN_REPARSE_POINT|syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(handle)
	var returned uint32
	return syscall.DeviceIoControl(handle, 0x000900a4, &buffer[0], uint32(len(buffer)), nil, 0, &returned, nil)
}

// Resolve junctions and short (8.3) names using the opened filesystem object.
func jsRealPath(path string) (string, error) {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	h, err := syscall.CreateFile(name, 0, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE, nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", err
	}
	defer syscall.CloseHandle(h)
	buffer := make([]uint16, 32768)
	n, _, callErr := jsFinalPathName.Call(uintptr(h), uintptr(unsafe.Pointer(&buffer[0])), uintptr(len(buffer)), 0)
	if n == 0 || n >= uintptr(len(buffer)) {
		return "", callErr
	}
	resolved := syscall.UTF16ToString(buffer[:n])
	if strings.HasPrefix(resolved, `\\?\UNC\`) {
		return `\\` + strings.TrimPrefix(resolved, `\\?\UNC\`), nil
	}
	return strings.TrimPrefix(resolved, `\\?\`), nil
}

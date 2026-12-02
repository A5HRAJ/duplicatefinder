package dirhandle

// Resolve returns the canonical path of the directory at path, read from the
// opened directory itself as Canon does, and closes it before returning.
//
// For a check that needs only the canonical path. Every action after it
// goes through File Station by that path, so a handle kept open would guard
// nothing — and an open handle on a disk that is unplugged makes DSM stop
// the daemon: DSM's unmount ends every process holding something open on
// the disk ("Kill the process … with /volumeUSB1/usbshare/…", measured on a
// DS124, DSM 7.4.1).
func Resolve(path string) (string, error) {
	h, err := Open(path)
	if err != nil {
		return "", err
	}
	defer h.Close()
	return h.Canon()
}

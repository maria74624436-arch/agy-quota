package main

import "os"

// logLimit is about 12 days of output at one round every 5 minutes.
const logLimit = 1 << 20

// logFile appends to path. When a write would push the file past limit, the
// file first becomes path.1, replacing the previous one. The file is opened
// for every write, so it may be moved or deleted at any time.
type logFile struct {
	path  string
	limit int64
}

func (l *logFile) Write(p []byte) (int, error) {
	if info, err := os.Stat(l.path); err == nil && info.Size() > 0 && info.Size()+int64(len(p)) > l.limit {
		// If this fails, a log that is too long is better than none.
		_ = os.Rename(l.path, l.path+".1")
	}
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, err
	}
	n, err := f.Write(p)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return n, err
}

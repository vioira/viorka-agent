package app

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"syscall"
	"time"
)

// OpenRC starts the Agent directly. Use the local syslog socket and keep
// diagnostics available during a syslog restart without spawning a logger.
type openRCLog struct {
	mu               sync.Mutex
	socket, fallback string
	stderr           io.Writer
	conn             net.Conn
	retry            time.Time
}

func (l *openRCLog) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn != nil {
		l.conn.Close()
		l.conn = nil
	}
}

func (l *openRCLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.conn == nil && !now.Before(l.retry) {
		// syslogd normally provides a datagram socket. Some installations use a stream.
		for _, network := range []string{"unixgram", "unix"} {
			conn, err := net.DialTimeout(network, l.socket, 100*time.Millisecond)
			if err == nil {
				l.conn = conn
				break
			}
		}
		l.retry = now.Add(time.Second)
	}
	if l.conn != nil {
		msg := fmt.Appendf(nil, "<30>%s viorka-agent[%d]: ", now.Format(time.Stamp), os.Getpid())
		msg = append(msg, bytes.TrimSuffix(p, []byte("\n"))...)
		if l.conn.LocalAddr().Network() == "unix" {
			msg = append(msg, 0)
		}
		if err := l.conn.SetWriteDeadline(now.Add(100 * time.Millisecond)); err == nil {
			if n, err := l.conn.Write(msg); n == len(msg) && err == nil {
				return len(p), nil
			}
		}
		l.conn.Close()
		l.conn = nil
		l.retry = now.Add(time.Second)
	}
	if err := l.save(p); err != nil {
		return l.stderr.Write(p)
	}
	return len(p), nil
}

func (l *openRCLog) save(p []byte) error {
	const limit = 256 << 10
	if len(p) > limit {
		return errors.New("log entry exceeds fallback capacity")
	}
	f, err := os.OpenFile(l.fallback, os.O_CREATE|os.O_APPEND|os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	// A supervised update may have a worker and launcher logging concurrently.
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Sys().(*syscall.Stat_t).Nlink != 1 {
		return errors.New("unsafe OpenRC fallback log")
	}
	if st.Size()+int64(len(p)) > limit {
		if err := f.Truncate(0); err != nil {
			return err
		}
	}
	_, err = f.Write(p)
	return err
}

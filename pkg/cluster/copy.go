package cluster

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/cluster/transport"
)

// SnapshotCopyPath belongs only to the authenticated member listener.
const SnapshotCopyPath = "/_cluster/snapshot-copy"

// SendSnapshotCopy streams one archive without replaying the upload. The
// recipient claims and completes its own copy; only its persisted state can
// tell the sender whether a lost response needs another transfer later.
func SendSnapshotCopy(ctx context.Context, mux transport.Mux, node, addr, snapshotID string, export func(context.Context, io.Writer) error) error {
	exportCtx, cancelExport := context.WithCancel(ctx)
	pr, pw := io.Pipe()
	stopUpload := func() {
		cancelExport()
		_ = pr.Close()
	}
	defer stopUpload()
	query := url.Values{"id": {snapshotID}}
	u := url.URL{Scheme: "https", Host: addr, Path: SnapshotCopyPath, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), pr)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/zstd")
	req.Header.Set("Expect", "100-continue")
	req.Close = true
	client := &http.Transport{
		DisableKeepAlives:     true,
		ExpectContinueTimeout: time.Duration(math.MaxInt64),
		DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			conn, err := mux.Dial(ctx, addr, transport.ALPNHTTP)
			if err != nil {
				return nil, err
			}
			// The mux authenticates a member; this archive is for a particular
			// member even if a stale address now points to a different one.
			peer, ok := conn.(interface{ ConnectionState() tls.ConnectionState })
			if ok {
				if certs := peer.ConnectionState().PeerCertificates; len(certs) > 0 && certs[0].Subject.CommonName == node {
					return snapshotCopyConn{Conn: conn, stopUpload: stopUpload}, nil
				}
			}
			conn.Close()
			return nil, fmt.Errorf("snapshot copy dialed %s but did not authenticate %q", addr, node)
		},
	}
	done := make(chan error, 1)
	go func() {
		err := export(exportCtx, pw)
		_ = pw.CloseWithError(err)
		done <- err
	}()
	resp, err := client.RoundTrip(req)
	if resp != nil {
		resp.Body.Close()
	}
	// A CPU refusal or a competing lease can arrive before the exporter has
	// finished. Unblock it before allowing the worker to start another copy.
	stopUpload()
	exportErr := <-done
	if err != nil {
		if exportErr != nil && !errors.Is(exportErr, io.ErrClosedPipe) && !errors.Is(exportErr, context.Canceled) {
			return fmt.Errorf("export snapshot archive: %w (transfer: %v)", exportErr, err)
		}
		return err
	}
	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusUnprocessableEntity, http.StatusConflict:
		return nil
	default:
		return fmt.Errorf("snapshot copy to %s: %s", node, resp.Status)
	}
}

// HTTP waits for its writer to exit when the connection fails. Closing the
// socket alone cannot interrupt a writer waiting on the archive producer.
type snapshotCopyConn struct {
	net.Conn
	stopUpload func()
}

func (c snapshotCopyConn) Close() error {
	c.stopUpload()
	return c.Conn.Close()
}

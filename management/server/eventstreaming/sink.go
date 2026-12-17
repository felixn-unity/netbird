package eventstreaming

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	maxErrorBody = 512
	httpTimeout  = time.Minute
	dialTimeout  = 10 * time.Second
)

// sink sends batches of one log type to a platform. A nil error means the
// platform accepted every record, so the cursor may move past them.
type sink interface {
	send(ctx context.Context, lt LogType, recs []Record) error
	limits() batchLimits
}

// batchLimits shapes the shipper: up to maxRecords per send, and a pause of
// interval when there is nothing more to send.
type batchLimits struct {
	maxRecords int
	interval   time.Duration
}

// sinkOptions lets tests reach local fake platforms.
type sinkOptions struct {
	httpClient  *http.Client
	awsEndpoint string
}

func newSink(d *decoded, opts sinkOptions) (sink, error) {
	client := opts.httpClient
	if client == nil {
		client = newOutboundClient()
	}
	switch d.Platform {
	case PlatformGenericHTTP:
		return newGenericHTTPSink(d.config, client)
	case PlatformDatadog:
		return newDatadogSink(d.config, client), nil
	case PlatformS3:
		return newS3Sink(d.ID, d.config, client, opts.awsEndpoint), nil
	case PlatformFirehose:
		return newFirehoseSink(d.config, client, opts.awsEndpoint), nil
	default:
		return nil, fmt.Errorf("unsupported platform %q", d.Platform)
	}
}

// newOutboundClient returns the client every sink uses. It ignores proxy
// variables, follows no redirects and refuses loopback, link-local and
// multicast addresses, so an integration URL cannot reach the management host
// itself or a cloud metadata endpoint. Private ranges stay allowed, because
// internal collectors are the usual target.
func newOutboundClient() *http.Client {
	dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second, Control: refuseInternalAddress}
	return &http.Client{
		Timeout: httpTimeout,
		Transport: &http.Transport{
			DialContext:           dialer.DialContext,
			ForceAttemptHTTP2:     true,
			TLSHandshakeTimeout:   dialTimeout,
			ResponseHeaderTimeout: 30 * time.Second,
			MaxIdleConnsPerHost:   4,
			IdleConnTimeout:       90 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func refuseInternalAddress(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("parse dial address: %w", err)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("parse dial address: %w", err)
	}
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return errors.New("destination address is not allowed for event streaming")
	}
	return nil
}

// post sends body and treats any 2xx answer as success.
func post(ctx context.Context, client *http.Client, url string, headers map[string]string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("post to %s: %w", req.URL.Host, err)
	}
	defer closeBody(resp)
	return checkResponse(req.URL.Host, resp)
}

// closeBody drains a little of the body so the connection can be reused.
func closeBody(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if err := resp.Body.Close(); err != nil {
		log.Tracef("event streaming: close response body: %v", err)
	}
}

func checkResponse(host string, resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	return fmt.Errorf("%s answered %s: %s", host, resp.Status, bytes.TrimSpace(snippet))
}

func gzipBytes(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		return nil, fmt.Errorf("compress: %w", err)
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("compress: %w", err)
	}
	return buf.Bytes(), nil
}

// chunkBySize splits items into groups of at most maxItems whose sizes sum to
// at most maxBytes. A single item larger than maxBytes gets a group of its own.
func chunkBySize(items [][]byte, maxItems, maxBytes int) [][][]byte {
	var chunks [][][]byte
	var cur [][]byte
	size := 0
	for _, it := range items {
		if len(cur) > 0 && (len(cur) == maxItems || size+len(it) > maxBytes) {
			chunks = append(chunks, cur)
			cur, size = nil, 0
		}
		cur = append(cur, it)
		size += len(it)
	}
	if len(cur) > 0 {
		chunks = append(chunks, cur)
	}
	return chunks
}

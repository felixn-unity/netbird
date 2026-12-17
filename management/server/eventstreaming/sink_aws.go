package eventstreaming

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	log "github.com/sirupsen/logrus"
)

const (
	s3MaxRecords         = 10000
	s3Interval           = time.Minute
	firehoseMaxRecords   = 500
	firehoseMaxBody      = 4 << 20
	firehoseMaxRecord    = 1000 << 10
	firehoseInterval     = 2 * time.Second
	firehoseAttempts     = 3
	firehoseRetryBackoff = 500 * time.Millisecond
	firehoseTarget       = "Firehose_20150804.PutRecordBatch"
)

// staticCredentials uses only the keys the account configured. The default
// AWS chain is never consulted, so an integration cannot borrow the identity
// of the host management runs on.
func staticCredentials(cfg map[string]string) aws.CredentialsProvider {
	return aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(cfg[keyAccessKey], cfg[keySecretKey], ""))
}

// s3Sink writes each batch as one gzipped NDJSON object. The key is derived
// from the batch's positions, so a batch resent after a crash overwrites the
// same object instead of duplicating it.
type s3Sink struct {
	integrationID int64
	client        *s3.Client
	bucket        string
	prefix        string
}

func newS3Sink(id int64, cfg map[string]string, client *http.Client, endpoint string) *s3Sink {
	opts := s3.Options{
		Region:      cfg[keyRegion],
		Credentials: staticCredentials(cfg),
		HTTPClient:  client,
	}
	if endpoint != "" {
		opts.BaseEndpoint = aws.String(endpoint)
		opts.UsePathStyle = true
	}
	return &s3Sink{integrationID: id, client: s3.New(opts), bucket: cfg[keyBucketName], prefix: cfg[keyPrefix]}
}

func (s *s3Sink) limits() batchLimits {
	return batchLimits{maxRecords: s3MaxRecords, interval: s3Interval}
}

func (s *s3Sink) send(ctx context.Context, lt LogType, recs []Record) error {
	if len(recs) == 0 {
		return nil
	}
	lines := make([][]byte, len(recs))
	for i := range recs {
		lines[i] = recs[i].Body
	}
	body, err := gzipBytes(joinLines(lines))
	if err != nil {
		return err
	}
	key := s.objectKey(lt, recs)
	_, err = s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:          aws.String(s.bucket),
		Key:             aws.String(key),
		Body:            bytes.NewReader(body),
		ContentLength:   aws.Int64(int64(len(body))),
		ContentType:     aws.String(contentTypeNDJSON),
		ContentEncoding: aws.String("gzip"),
	})
	if err != nil {
		return fmt.Errorf("put s3 object: %w", err)
	}
	return nil
}

func (s *s3Sink) objectKey(lt LogType, recs []Record) string {
	first, last := recs[0], recs[len(recs)-1]
	return fmt.Sprintf("%snetbird/%s/%s/%d-%020d-%020d.ndjson.gz",
		s.prefix, lt, first.Timestamp.UTC().Format("2006/01/02/15"), s.integrationID, first.Position, last.Position)
}

// firehoseSink calls PutRecordBatch directly, signed with SigV4, and retries
// only the records Firehose reports as failed.
type firehoseSink struct {
	client   *http.Client
	creds    aws.CredentialsProvider
	signer   *v4.Signer
	region   string
	stream   string
	endpoint string
}

func newFirehoseSink(cfg map[string]string, client *http.Client, endpoint string) *firehoseSink {
	if endpoint == "" {
		endpoint = fmt.Sprintf("https://firehose.%s.amazonaws.com/", cfg[keyRegion])
	}
	return &firehoseSink{
		client:   client,
		creds:    staticCredentials(cfg),
		signer:   v4.NewSigner(),
		region:   cfg[keyRegion],
		stream:   cfg[keyStreamName],
		endpoint: endpoint,
	}
}

func (s *firehoseSink) limits() batchLimits {
	return batchLimits{maxRecords: firehoseMaxRecords, interval: firehoseInterval}
}

type firehoseRecord struct {
	Data string `json:"Data"`
}

type firehoseRequest struct {
	DeliveryStreamName string           `json:"DeliveryStreamName"`
	Records            []firehoseRecord `json:"Records"`
}

type firehoseResponse struct {
	FailedPutCount   int `json:"FailedPutCount"`
	RequestResponses []struct {
		ErrorCode    string `json:"ErrorCode"`
		ErrorMessage string `json:"ErrorMessage"`
	} `json:"RequestResponses"`
}

func (s *firehoseSink) send(ctx context.Context, lt LogType, recs []Record) error {
	records := make([][]byte, 0, len(recs))
	for i := range recs {
		data := append(append([]byte{}, recs[i].Body...), '\n')
		if len(data) > firehoseMaxRecord {
			log.Warnf("event streaming: dropping %s record %s larger than Firehose's record limit", lt, recs[i].ID)
			continue
		}
		records = append(records, data)
	}
	// Base64 grows each record by a third; budget the request body for that.
	for _, chunk := range chunkBySize(records, firehoseMaxRecords, firehoseMaxBody*3/4) {
		if err := s.putWithRetry(ctx, chunk); err != nil {
			return err
		}
	}
	return nil
}

func (s *firehoseSink) putWithRetry(ctx context.Context, records [][]byte) error {
	pending := records
	var lastErr string
	for attempt := 0; attempt < firehoseAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(firehoseRetryBackoff << attempt):
			}
		}
		resp, err := s.put(ctx, pending)
		if err != nil {
			return err
		}
		if resp.FailedPutCount == 0 {
			return nil
		}
		var failed [][]byte
		for i, r := range resp.RequestResponses {
			if r.ErrorCode != "" && i < len(pending) {
				failed = append(failed, pending[i])
				lastErr = r.ErrorCode
			}
		}
		if len(failed) == 0 {
			return fmt.Errorf("firehose reported %d failed records without details", resp.FailedPutCount)
		}
		pending = failed
	}
	return fmt.Errorf("firehose rejected %d records: %s", len(pending), lastErr)
}

func (s *firehoseSink) put(ctx context.Context, records [][]byte) (*firehoseResponse, error) {
	payload := firehoseRequest{DeliveryStreamName: s.stream, Records: make([]firehoseRecord, len(records))}
	for i, r := range records {
		payload.Records[i].Data = base64.StdEncoding.EncodeToString(r)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode firehose request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build firehose request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", firehoseTarget)

	creds, err := s.creds.Retrieve(ctx)
	if err != nil {
		return nil, fmt.Errorf("firehose credentials: %w", err)
	}
	sum := sha256.Sum256(body)
	if err := s.signer.SignHTTP(ctx, creds, req, hex.EncodeToString(sum[:]), "firehose", s.region, time.Now()); err != nil {
		return nil, fmt.Errorf("sign firehose request: %w", err)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("post to firehose: %w", err)
	}
	defer closeBody(resp)
	if resp.StatusCode != http.StatusOK {
		return nil, checkResponse(req.URL.Host, resp)
	}
	var out firehoseResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode firehose response: %w", err)
	}
	return &out, nil
}

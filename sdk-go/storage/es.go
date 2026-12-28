package storage

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/elastic/go-elasticsearch/v7"
	"github.com/elastic/go-elasticsearch/v7/esapi"
	elasticsearch8 "github.com/elastic/go-elasticsearch/v8"

	"github.com/jumpserver/koko/sdk-go/logger"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

const (
	defaultESProbeTimeout   = 10 * time.Second
	defaultESRequestTimeout = 30 * time.Second
	maxESProbeBodyBytes     = 1 << 20
	maxESBulkRespBodyBytes  = 64 << 20
)

type ESCommandStorage struct {
	Hosts   []string
	Index   string
	DocType string

	IsDataStream       bool
	InsecureSkipVerify bool

	probeTimeout   time.Duration
	requestTimeout time.Duration
}

func (es ESCommandStorage) effectiveProbeTimeout() time.Duration {
	if es.probeTimeout > 0 {
		return es.probeTimeout
	}
	return defaultESProbeTimeout
}

func (es ESCommandStorage) effectiveRequestTimeout() time.Duration {
	if es.requestTimeout > 0 {
		return es.requestTimeout
	}
	return defaultESRequestTimeout
}

func (es ESCommandStorage) normalizedHosts() ([]string, error) {
	hosts := make([]string, 0, len(es.Hosts))
	for _, host := range es.Hosts {
		host = strings.TrimSpace(host)
		if host == "" {
			continue
		}
		u, err := url.Parse(host)
		if err != nil {
			return nil, errors.New("invalid elasticsearch host")
		}
		if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return nil, fmt.Errorf("invalid elasticsearch host %q", u.Redacted())
		}
		hosts = append(hosts, host)
	}
	if len(hosts) == 0 {
		return nil, errors.New("elasticsearch hosts is empty")
	}
	return hosts, nil
}

func (es ESCommandStorage) newHTTPTransport() *http.Transport {
	var transport *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
		transport = base.Clone()
	} else {
		transport = &http.Transport{}
	}
	var tlsCfg *tls.Config
	if transport.TLSClientConfig != nil {
		tlsCfg = transport.TLSClientConfig.Clone()
	} else {
		tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	if tlsCfg.MinVersion < tls.VersionTLS12 {
		tlsCfg.MinVersion = tls.VersionTLS12
	}
	tlsCfg.InsecureSkipVerify = es.InsecureSkipVerify
	transport.TLSClientConfig = tlsCfg
	return transport
}

func (es ESCommandStorage) BulkSave(commands []*model.Command) error {
	if len(commands) == 0 {
		return nil
	}
	major, err := es.probeMajorVersion()
	if err != nil {
		return err
	}
	if major > 0 && major < 8 {
		return es.BulkSaveEs(commands)
	}
	// ES 8/9+ and restricted clusters without version access use typeless bulk.
	return es.bulkSaveEs8(commands, major == 0)
}

func (es ESCommandStorage) TypeName() string {
	return "es"
}

type bulkActionResponse struct {
	Status int `json:"status"`
	Error  struct {
		Type string `json:"type"`
	} `json:"error"`
}

// https://www.elastic.co/guide/en/elasticsearch/reference/master/docs-bulk.html#bulk-api-response-body
type bulkResponse struct {
	Items []map[string]*bulkActionResponse `json:"items"`
}

func (es ESCommandStorage) bulkActionBuffer(action string, commands []*model.Command) *bytes.Buffer {
	var buf bytes.Buffer
	for _, item := range commands {
		meta := []byte(fmt.Sprintf(`{ "%s" : { } }%s`, action, "\n"))
		data, _ := json.Marshal(item)
		data = append(data, "\n"...)
		buf.Write(meta)
		buf.Write(data)
	}
	return &buf
}

// The v7 client checks the product with GET before sending its first bulk POST.
// A failed check leaves the whole batch safe to send to Core.
type bulkTransport struct {
	*http.Transport
	attempted bool
}

func (t *bulkTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost {
		// v7 retries io.EOF even with DisableRetry.
		if t.attempted {
			return nil, service.ErrCommandUnconfirmed
		}
		t.attempted = true
	}
	return t.Transport.RoundTrip(req)
}

func (es ESCommandStorage) BulkSaveEs(commands []*model.Command) error {
	if len(commands) == 0 {
		return nil
	}
	action := "index"
	if es.IsDataStream {
		action = "create"
	}
	buf := es.bulkActionBuffer(action, commands)
	esClient, transport, err := es.createEsClient()
	if err != nil {
		logger.Errorf("ES new client err: %s", err)
		return err
	}
	defer transport.CloseIdleConnections()

	ctx, cancel := context.WithTimeout(context.Background(), es.effectiveRequestTimeout())
	defer cancel()
	opts := []func(*esapi.BulkRequest){
		esClient.Bulk.WithContext(ctx),
		esClient.Bulk.WithIndex(es.Index),
	}
	if !es.IsDataStream && es.DocType != "" {
		opts = append(opts, esClient.Bulk.WithDocumentType(es.DocType))
	}
	response, err := esClient.Bulk(buf, opts...)
	if err != nil {
		if !transport.attempted {
			return err
		}
		return esTransportError(err)
	}
	if response == nil || response.Body == nil {
		return service.ErrCommandUnconfirmed
	}
	defer response.Body.Close()
	return es.handleResp(action, response.StatusCode, response.Body, commands)
}

func (es ESCommandStorage) BulkSaveEs8(commands []*model.Command) error {
	return es.bulkSaveEs8(commands, false)
}

func (es ESCommandStorage) bulkSaveEs8(commands []*model.Command, tryLegacy bool) error {
	if len(commands) == 0 {
		return nil
	}
	action := "index"
	if es.IsDataStream {
		action = "create"
	}
	buf := es.bulkActionBuffer(action, commands)
	esClient, transport, err := es.createEs8Client()
	if err != nil {
		logger.Errorf("ES8 new client err: %s", err)
		return err
	}
	defer transport.CloseIdleConnections()

	ctx, cancel := context.WithTimeout(context.Background(), es.effectiveRequestTimeout())
	defer cancel()
	response, err := esClient.Bulk(buf,
		esClient.Bulk.WithContext(ctx),
		esClient.Bulk.WithIndex(es.Index))
	if err != nil {
		return esTransportError(err)
	}
	if response == nil || response.Body == nil {
		return service.ErrCommandUnconfirmed
	}
	// Only retry a legacy endpoint after a request-level protocol rejection.
	// A lost response or a partial write must never repeat the whole batch.
	if tryLegacy {
		switch response.StatusCode {
		case http.StatusBadRequest, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotAcceptable:
			_ = response.Body.Close()
			return es.BulkSaveEs(commands)
		}
	}
	defer response.Body.Close()
	return es.handleResp(action, response.StatusCode, response.Body, commands)
}

func esTransportError(err error) error {
	if service.CommandWriteRejected(0, err) {
		return err
	}
	return service.ErrCommandUnconfirmed
}

func (es ESCommandStorage) handleResp(action string, status int, reader io.Reader, commands []*model.Command) error {
	if service.CommandWriteRejected(status, nil) {
		return fmt.Errorf("ES bulk request rejected (HTTP %d)", status)
	}
	if reader == nil || status < 200 || status >= 300 {
		return service.ErrCommandUnconfirmed
	}
	var blk bulkResponse
	limited := io.LimitReader(reader, maxESBulkRespBodyBytes)
	if json.NewDecoder(limited).Decode(&blk) != nil || len(blk.Items) != len(commands) {
		return service.ErrCommandUnconfirmed
	}
	var result PartialBulkError
	for i, d := range blk.Items {
		item := d[action]
		if item == nil {
			logger.Warnf("ES bulk response item %d missing expected %q action", i, action)
			continue
		}
		switch {
		case item.Status >= 200 && item.Status < 300:
			result.Stored++
		case service.CommandWriteRejected(item.Status, nil):
			logger.Errorf("ES command rejected (HTTP %d, %s)", item.Status, item.Error.Type)
			result.Failed = append(result.Failed, commands[i])
		default:
			logger.Warnf("ES command write unconfirmed (HTTP %d, %s)", item.Status, item.Error.Type)
		}
	}
	if result.Stored != len(commands) {
		if result.Stored == 0 && len(result.Failed) == 0 {
			return service.ErrCommandUnconfirmed
		}
		return &result
	}
	logger.Debugf("ES bulk saved %d commands", result.Stored)
	return nil
}

func (es ESCommandStorage) IsEs8() bool {
	return es.majorVersion() >= 8
}

func parseESMajorVersion(version string) int {
	majorPart, _, _ := strings.Cut(strings.TrimSpace(version), ".")
	major, err := strconv.Atoi(majorPart)
	if err != nil || major <= 0 {
		return 0
	}
	return major
}

func isESProbeTransientFailure(statusCode int) bool {
	if statusCode == http.StatusRequestTimeout || statusCode == http.StatusTooManyRequests {
		return true
	}
	return statusCode >= http.StatusInternalServerError && statusCode != http.StatusNotImplemented
}

func (es ESCommandStorage) probeMajorVersion() (int, error) {
	esClient, transport, err := es.createEsClient()
	if err != nil {
		return 0, err
	}
	defer transport.CloseIdleConnections()

	ctx, cancel := context.WithTimeout(context.Background(), es.effectiveProbeTimeout())
	defer cancel()
	// Client.Info would perform its own additional product probe before GET /.
	resp, err := (esapi.InfoRequest{}).Do(ctx, esClient.Transport)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return 0, err
	}
	if resp == nil {
		return 0, nil
	}
	if resp.Body != nil {
		defer resp.Body.Close()
	}
	if isESProbeTransientFailure(resp.StatusCode) {
		return 0, fmt.Errorf("ES version probe rejected (HTTP %d)", resp.StatusCode)
	}
	if resp.Body == nil || resp.IsError() {
		return 0, nil
	}
	var info InfoResponse
	if json.NewDecoder(io.LimitReader(resp.Body, maxESProbeBodyBytes)).Decode(&info) != nil {
		return 0, nil
	}
	return parseESMajorVersion(info.Version.Number), nil
}

func (es ESCommandStorage) majorVersion() int {
	major, err := es.probeMajorVersion()
	if err != nil {
		return 0
	}
	return major
}

func (es ESCommandStorage) createEsClient() (*elasticsearch.Client, *bulkTransport, error) {
	hosts, err := es.normalizedHosts()
	if err != nil {
		return nil, nil, err
	}
	transport := es.newHTTPTransport()
	bulk := &bulkTransport{Transport: transport}
	client, err := elasticsearch.NewClient(elasticsearch.Config{
		Addresses:    hosts,
		Transport:    bulk,
		DisableRetry: true,
	})
	if err != nil {
		transport.CloseIdleConnections()
		return nil, nil, err
	}
	return client, bulk, nil
}

func (es ESCommandStorage) createEs8Client() (*elasticsearch8.Client, *http.Transport, error) {
	hosts, err := es.normalizedHosts()
	if err != nil {
		return nil, nil, err
	}
	transport := es.newHTTPTransport()
	client, err := elasticsearch8.NewClient(elasticsearch8.Config{
		Addresses:    hosts,
		Transport:    transport,
		DisableRetry: true,
	})
	if err != nil {
		transport.CloseIdleConnections()
		return nil, nil, err
	}
	return client, transport, nil
}

type InfoResponse struct {
	Version Version `json:"version"`
}

type Version struct {
	BuildDate string `json:"build_date"`
	Number    string `json:"number"`
}

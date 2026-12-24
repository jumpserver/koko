package storage

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/elastic/go-elasticsearch/v7"
	"github.com/elastic/go-elasticsearch/v7/esapi"
	elasticsearch8 "github.com/elastic/go-elasticsearch/v8"

	"github.com/jumpserver/koko/sdk-go/logger"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

type ESCommandStorage struct {
	Hosts   []string
	Index   string
	DocType string

	IsDataStream       bool
	InsecureSkipVerify bool
}

func (es ESCommandStorage) BulkSave(commands []*model.Command) error {
	major := es.majorVersion()
	if major == '6' || major == '7' {
		return es.BulkSaveEs(commands)
	}
	// ES 8/9 and restricted clusters without version access use typeless bulk.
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
	http.RoundTripper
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
	return t.RoundTripper.RoundTrip(req)
}

func (es ESCommandStorage) BulkSaveEs(commands []*model.Command) error {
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
	response, err := esClient.Bulk(buf,
		esClient.Bulk.WithIndex(es.Index), esClient.Bulk.WithDocumentType(es.DocType))
	if err != nil {
		if !transport.attempted {
			return err
		}
		return esTransportError(err)
	}
	defer response.Body.Close()
	return es.handleResp(action, response.StatusCode, response.Body, commands)
}

func (es ESCommandStorage) BulkSaveEs8(commands []*model.Command) error {
	return es.bulkSaveEs8(commands, false)
}

func (es ESCommandStorage) bulkSaveEs8(commands []*model.Command, tryLegacy bool) error {
	action := "index"
	if es.IsDataStream {
		action = "create"
	}
	buf := es.bulkActionBuffer(action, commands)
	esClient, err := es.createEs8Client()
	if err != nil {
		logger.Errorf("ES8 new client err: %s", err)
		return err
	}
	response, err := esClient.Bulk(buf, esClient.Bulk.WithIndex(es.Index))
	if err != nil {
		return esTransportError(err)
	}
	defer response.Body.Close()
	// Only retry a legacy endpoint after a request-level protocol rejection.
	// A lost response or a partial write must never repeat the whole batch.
	if tryLegacy {
		switch response.StatusCode {
		case http.StatusBadRequest, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotAcceptable:
			return es.BulkSaveEs(commands)
		}
	}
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
	var blk bulkResponse
	if status < 200 || status >= 300 || json.NewDecoder(reader).Decode(&blk) != nil || len(blk.Items) != len(commands) {
		return service.ErrCommandUnconfirmed
	}
	var result PartialBulkError
	for i, d := range blk.Items {
		item := d[action]
		if item == nil {
			continue
		}
		switch {
		case item.Status >= 200 && item.Status < 300:
			result.Stored++
		case item.Status >= 400 && item.Status < 600:
			logger.Errorf("ES command rejected (HTTP %d, %s)", item.Status, item.Error.Type)
			result.Failed = append(result.Failed, commands[i])
		}
	}
	if result.Stored != len(commands) {
		return &result
	}
	logger.Debugf("ES bulk saved %d commands", result.Stored)
	return nil
}

func (es ESCommandStorage) IsEs8() bool {
	major := es.majorVersion()
	return major == '8' || major == '9'
}

func (es ESCommandStorage) majorVersion() byte {
	esClient, _, err := es.createEsClient()
	if err != nil {
		return 0
	}
	// Client.Info would perform its own additional product probe before GET /.
	resp, err := (esapi.InfoRequest{}).Do(context.Background(), esClient.Transport)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	var info InfoResponse
	if resp.IsError() || json.NewDecoder(resp.Body).Decode(&info) != nil || info.Version.Number == "" {
		return 0
	}
	return info.Version.Number[0]
}

func (es ESCommandStorage) createEsClient() (*elasticsearch.Client, *bulkTransport, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	tlsClientConfig := &tls.Config{InsecureSkipVerify: es.InsecureSkipVerify}
	transport.TLSClientConfig = tlsClientConfig
	bulk := &bulkTransport{RoundTripper: transport}
	client, err := elasticsearch.NewClient(elasticsearch.Config{Addresses: es.Hosts, Transport: bulk, DisableRetry: true})
	return client, bulk, err
}

func (es ESCommandStorage) createEs8Client() (*elasticsearch8.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	tlsClientConfig := &tls.Config{InsecureSkipVerify: es.InsecureSkipVerify}
	transport.TLSClientConfig = tlsClientConfig
	cfg := elasticsearch8.Config{Addresses: es.Hosts, Transport: transport, DisableRetry: true}
	return elasticsearch8.NewClient(cfg)
}

type InfoResponse struct {
	Version Version `json:"version"`
}

type Version struct {
	BuildDate string `json:"build_date"`
	Number    string `json:"number"`
}

package httplib

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

type AuthSign interface {
	Sign(req *http.Request) error
}

var debugDev = false

func init() {
	debugEnv := os.Getenv("DEBUG_DEV")
	if strings.EqualFold(debugEnv, "true") || strings.EqualFold(debugEnv, "1") {
		debugDev = true
	}
}

const miniTimeout = time.Second * 30

type Opt func(*opt)

type opt struct {
	insecure bool
}

func WithInsecure() Opt {
	return func(c *opt) {
		c.insecure = true
	}
}

func NewClient(baseUrl string, timeout time.Duration, settings ...Opt) (*Client, error) {
	_, err := url.Parse(baseUrl)
	if err != nil {
		return nil, err
	}
	if timeout < miniTimeout {
		timeout = miniTimeout
	}

	var cfg opt
	for _, setter := range settings {
		setter(&cfg)
	}
	jar := &customCookieJar{
		data: map[string]string{},
	}
	con := http.Client{
		Timeout:   timeout,
		Jar:       jar,
		Transport: NewTransport(cfg.insecure),
	}
	return &Client{
		cfg:     &cfg,
		Timeout: timeout,
		baseUrl: baseUrl,
		cookies: make(map[string]string),
		headers: make(map[string]string),
		http:    &con,
	}, nil
}

type Client struct {
	Timeout  time.Duration
	baseUrl  string
	cookies  map[string]string
	headers  map[string]string
	http     *http.Client
	authSign AuthSign
	cfg      *opt

	extraResponse any
}

// WithResponse returns an independent copy that also decodes JSON responses
// into target. It shares the HTTP connection pool and retains no response bytes.
// Reusing the copy writes each response into the same target.
func (c *Client) WithResponse(target any) *Client {
	client := *c
	client.cookies = maps.Clone(c.cookies)
	client.headers = maps.Clone(c.headers)
	client.extraResponse = target
	return &client
}

func (c *Client) Clone() Client {
	jar := &customCookieJar{
		data: map[string]string{},
	}
	con := http.Client{
		Timeout:   c.Timeout,
		Jar:       jar,
		Transport: NewTransport(c.cfg.insecure),
	}
	return Client{
		Timeout:       c.Timeout,
		baseUrl:       c.baseUrl,
		cookies:       make(map[string]string),
		headers:       make(map[string]string),
		http:          &con,
		cfg:           c.cfg,
		extraResponse: c.extraResponse,
	}

}

func (c *Client) SetCookie(key string, value string) {
	c.cookies[key] = value
}

func (c *Client) SetHeader(key, value string) {
	c.headers[key] = value
}

func (c *Client) SetAuthSign(auth AuthSign) {
	c.authSign = auth
}

func (c *Client) setReqAuthHeader(r *http.Request) error {
	if len(c.cookies) != 0 {
		for k, v := range c.cookies {
			co := http.Cookie{Name: k, Value: v}
			r.AddCookie(&co)
		}
	}
	if c.authSign != nil {
		return c.authSign.Sign(r)
	}
	return nil
}

func (c *Client) setReqHeaders(req *http.Request) error {
	if len(c.headers) != 0 {
		for k, v := range c.headers {
			req.Header.Set(k, v)
		}
	}
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.setReqAuthHeader(req)
}

func (c *Client) parseQueryUrl(reqUrl string, params []map[string]string) string {
	if len(params) < 1 {
		return reqUrl
	}
	query := url.Values{}
	for _, item := range params {
		for k, v := range item {
			query.Add(k, v)
		}
	}
	if strings.Contains(reqUrl, "?") {
		reqUrl += "&" + query.Encode()
	} else {
		reqUrl += "?" + query.Encode()
	}
	return reqUrl
}

func (c *Client) parseUrl(reqUrl string, params []map[string]string) string {
	reqUrl = c.parseQueryUrl(reqUrl, params)
	if c.baseUrl != "" {
		reqUrl = strings.TrimSuffix(c.baseUrl, "/") + reqUrl
	}
	return reqUrl
}

func (c *Client) newRequest(method, reqUrl string, data interface{}, params []map[string]string) (*http.Request, error) {
	reqUrl = c.parseUrl(reqUrl, params)
	var (
		req *http.Request
		err error
	)
	if data != nil {
		dataRaw, err1 := json.Marshal(data)
		if err1 != nil {
			return nil, err1
		}
		reader := bytes.NewReader(dataRaw)
		req, err = http.NewRequest(method, reqUrl, reader)
	} else {
		req, err = http.NewRequest(method, reqUrl, nil)
	}
	if err != nil {
		return req, err
	}
	err = c.setReqHeaders(req)
	return req, err
}

func (c *Client) Do(method, reqUrl string, data, res interface{}, params ...map[string]string) (resp *http.Response, err error) {
	req, err := c.newRequest(method, reqUrl, data, params)
	if err != nil {
		return
	}
	start := time.Now()
	resp, err = c.http.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if debugDev {
		now := time.Now()
		date := now.Format("2006-01-02 15:04:05")
		fmt.Printf("%s [DEBUG_DEV] Request %s %s cost: %v\n", date, req.Method, req.URL, now.Sub(start))
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp, err
	}

	// If is buffer return the raw response body
	if buf, ok := res.(*bytes.Buffer); ok {
		buf.Write(body)
		return
	}
	// Unmarshal response body to result struct
	res = c.responseDestination(res)
	if res != nil {
		switch {
		case strings.Contains(resp.Header.Get("Content-Type"), "application/json"):
			err = json.Unmarshal(body, res)
			if err != nil {
				msg := fmt.Sprintf("%s %s failed, unmarshal '%s' response failed: %s",
					req.Method, req.URL, body, err)
				err = errors.New(msg)
				return
			}
		}
	}
	if resp.StatusCode >= 400 {
		msg := fmt.Sprintf("%s %s failed, get code: %d, %s", req.Method, req.URL, resp.StatusCode, body)
		err = errors.New(msg)
		return
	}
	return
}

func (c *Client) Get(reqUrl string, res interface{}, params ...map[string]string) (resp *http.Response, err error) {
	return c.Do("GET", reqUrl, nil, res, params...)
}

func (c *Client) Post(reqUrl string, data interface{}, res interface{}, params ...map[string]string) (resp *http.Response, err error) {
	return c.Do("POST", reqUrl, data, res, params...)
}

func (c *Client) Delete(reqUrl string, res interface{}, params ...map[string]string) (resp *http.Response, err error) {
	return c.Do("DELETE", reqUrl, nil, res, params...)
}

func (c *Client) Put(reqUrl string, data interface{}, res interface{}, params ...map[string]string) (resp *http.Response, err error) {
	return c.Do("PUT", reqUrl, data, res, params...)
}

func (c *Client) Patch(reqUrl string, data interface{}, res interface{}, params ...map[string]string) (resp *http.Response, err error) {
	return c.Do("PATCH", reqUrl, data, res, params...)
}

func (c *Client) UploadFile(reqUrl string, gFile string, res interface{}, params ...map[string]string) (err error) {
	reqUrl = c.parseUrl(reqUrl, params)
	return c.PostFileWithFields(reqUrl, gFile, nil, res)
}

func (c *Client) PostFileWithFields(reqUrl string, gFile string, fields map[string]string, res interface{}) error {
	return c.postFile(reqUrl, gFile, fields, res, 0)
}

// PostAuditFile allows large transfers to exceed the ordinary request timeout,
// while bounding both a stalled connection and the total time per attempt.
func (c *Client) PostAuditFile(url, file string, result any) error {
	return c.postFile(url, file, nil, result, c.Timeout)
}

type uploadProgress struct {
	io.Reader
	timer *time.Timer
	idle  time.Duration
}

func (p *uploadProgress) Read(b []byte) (int, error) {
	n, err := p.Reader.Read(b)
	if n > 0 {
		p.timer.Reset(p.idle)
	}
	return n, err
}

func (c *Client) postFile(reqUrl, gFile string, fields map[string]string, res any, idle time.Duration) error {
	fd, err := os.Open(gFile)
	if err != nil {
		return err
	}
	bufferFd := bufio.NewReader(fd)
	defer fd.Close()
	fi, err := fd.Stat()
	if err != nil {
		return err
	}
	var size = fi.Size()
	startPartBuf := bytes.NewBufferString("")
	partWriter := multipart.NewWriter(startPartBuf)
	for name, value := range fields {
		_ = partWriter.WriteField(name, value)
	}
	_, _ = partWriter.CreateFormFile("file", fi.Name())
	boundary := partWriter.Boundary()
	endString := fmt.Sprintf("\r\n--%s--\r\n", boundary)
	endPartBuf := bytes.NewBufferString(endString)
	bodyReader := io.MultiReader(startPartBuf, bufferFd, endPartBuf)
	contentLen := int64(startPartBuf.Len()) + size + int64(endPartBuf.Len())
	reqUrl = c.parseUrl(reqUrl, nil)
	req, err := http.NewRequest(http.MethodPost, reqUrl, bodyReader)
	if err != nil {
		return err
	}
	if err = c.setReqHeaders(req); err != nil {
		return err
	}
	req.ContentLength = contentLen
	req.Header.Set("Content-Type", partWriter.FormDataContentType())

	client := *c.http
	client.Timeout = 0
	if idle > 0 {
		// Budget one second per 64 KiB in addition to Core's request timeout.
		client.Timeout = idle + time.Duration(min(size/(64<<10), 24*60*60))*time.Second
		ctx, cancel := context.WithCancel(req.Context())
		defer cancel()
		timer := time.AfterFunc(idle, cancel)
		defer timer.Stop()
		req = req.WithContext(ctx)
		req.Body = io.NopCloser(&uploadProgress{Reader: bodyReader, timer: timer, idle: idle})
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return c.handleResp(resp, res)
}

func (c *Client) handleResp(resp *http.Response, res interface{}) (err error) {
	req := resp.Request
	// If is buffer return the raw response body
	if buf, ok := res.(*bytes.Buffer); ok {
		_, err = buf.ReadFrom(resp.Body)
		return err
	}
	res = c.responseDestination(res)
	if res != nil {
		switch {
		case strings.Contains(resp.Header.Get("Content-Type"), "application/json"):
			err = json.NewDecoder(resp.Body).Decode(res)
			if err != nil {
				msg := fmt.Sprintf("%s %s failed, json unmarshal failed: %s", req.Method, req.URL, err)
				return fmt.Errorf("%w: %s", err, msg)
			}
		}
	}
	if resp.StatusCode >= 400 {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		msg := fmt.Sprintf("%s %s failed, get code: %d %s",
			req.Method, req.URL, resp.StatusCode, buf.String())
		err = errors.New(msg)
		return
	}
	return nil
}

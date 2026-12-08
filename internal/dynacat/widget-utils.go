package dynacat

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html/template"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var imgSrcPattern = regexp.MustCompile(`(?i)<img([^>]*)\ssrc="([^"]*)"([^>]*)>`)

func rewriteImgSrcs(ctx context.Context, html template.HTML, providers *widgetProviders) template.HTML {
	if providers == nil {
		return html
	}
	result := imgSrcPattern.ReplaceAllStringFunc(string(html), func(match string) string {
		parts := imgSrcPattern.FindStringSubmatch(match)
		if len(parts) < 4 {
			return match
		}
		originalSrc := parts[2]
		newSrc := providers.SecureImageURL(ctx, originalSrc, false)
		if newSrc == originalSrc {
			return match
		}
		fallback := ` data-fallback-src="` + strings.ReplaceAll(originalSrc, `"`, `&quot;`) + `"`
		return "<img" + parts[1] + ` src="` + newSrc + `"` + parts[3] + fallback + ">"
	})
	return template.HTML(result)
}

var (
	errNoContent      = errors.New("failed to retrieve any content")
	errPartialContent = errors.New("failed to retrieve some of the content")
)

const defaultClientTimeout = 5 * time.Second

// Upstreams are not trusted to stop sending, so every buffered response body is bounded.
const maxResponseBytes = 16 << 20

var errResponseTooLarge = errors.New("response exceeds the maximum size of 16MB")

func readLimited(body io.Reader) ([]byte, error) {
	contents, err := io.ReadAll(io.LimitReader(body, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}

	if len(contents) > maxResponseBytes {
		return nil, errResponseTooLarge
	}

	return contents, nil
}

var defaultHTTPClient = &http.Client{
	Transport: &http.Transport{
		MaxIdleConnsPerHost: 10,
		Proxy:               http.ProxyFromEnvironment,
	},
	Timeout: defaultClientTimeout,
}

var defaultInsecureHTTPClient = &http.Client{
	Timeout: defaultClientTimeout,
	Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		Proxy:           http.ProxyFromEnvironment,
	},
}

// Re-checks every hop so a public host cannot redirect the fetch to a private address.
func checkPublicRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}

	return validatePublicFetchURL(req.URL.String())
}

func newPublicOnlyHTTPClient(base *http.Client) *http.Client {
	return &http.Client{
		Transport:     publicOnlyTransport(base.Transport),
		Timeout:       defaultClientTimeout,
		CheckRedirect: checkPublicRedirect,
	}
}

// publicOnlyTransport checks the address actually dialed, so a hostname can't
// pass validatePublicFetchURL and then resolve somewhere private (DNS
// rebinding). With an outbound proxy configured the dial goes to the proxy, so
// only the address check before the request applies.
func publicOnlyTransport(base http.RoundTripper) http.RoundTripper {
	t, ok := base.(*http.Transport)
	if !ok || outboundProxyConfigured() {
		return base
	}
	t = t.Clone()
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			if isDisallowedIP(net.ParseIP(host)) {
				return fmt.Errorf("refusing to connect to private address %s", host)
			}
			return nil
		},
	}
	t.DialContext = dialer.DialContext
	return t
}

func outboundProxyConfigured() bool {
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		if os.Getenv(name) != "" {
			return true
		}
	}
	return false
}

var publicOnlyHTTPClient = newPublicOnlyHTTPClient(defaultHTTPClient)

var publicOnlyInsecureHTTPClient = newPublicOnlyHTTPClient(defaultInsecureHTTPClient)

type requestDoer interface {
	Do(*http.Request) (*http.Response, error)
}

var dynacatUserAgentString = "DashDen/" + buildVersion + " +https://github.com/Spacegoose02/DashDen"
var userAgentPersistentVersion atomic.Int32

func getBrowserUserAgentHeader() string {
	if rand.IntN(2000) == 0 {
		userAgentPersistentVersion.Store(rand.Int32N(5))
	}

	version := strconv.Itoa(130 + int(userAgentPersistentVersion.Load()))
	return "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:" + version + ".0) Gecko/20100101 Firefox/" + version + ".0"
}

func setBrowserUserAgentHeader(request *http.Request) {
	request.Header.Set("User-Agent", getBrowserUserAgentHeader())
}

// Jellyfin/Emby 12+ rejects the legacy ?api_key= query param; use the header instead.
func jellyfinAuthHeader(token string) string {
	return fmt.Sprintf(`MediaBrowser Token="%s"`, token)
}

func fetchRequestBody(client requestDoer, request *http.Request) (int, []byte, error) {
	if request.Method == "" || request.Method == http.MethodGet {
		status, _, body, err := globalSharedFetcher.do(client, request, sharedFetchMaxAgeForRequest(request))
		return status, body, err
	}

	status, _, body, err := doRequestReadAll(client, request)
	return status, body, err
}

func decodeJsonFromRequest[T any](client requestDoer, request *http.Request) (T, error) {
	var result T

	status, body, err := fetchRequestBody(client, request)
	if err != nil {
		return result, err
	}

	if status != http.StatusOK {
		truncatedBody, _ := limitStringLength(string(body), 256)

		return result, fmt.Errorf(
			"unexpected status code %d from %s, response: %s",
			status,
			request.URL,
			truncatedBody,
		)
	}

	err = json.Unmarshal(body, &result)
	if err != nil {
		return result, err
	}

	return result, nil
}

func decodeJsonFromRequestTask[T any](client requestDoer) func(*http.Request) (T, error) {
	return func(request *http.Request) (T, error) {
		return decodeJsonFromRequest[T](client, request)
	}
}

func decodeXmlFromRequest[T any](client requestDoer, request *http.Request) (T, error) {
	var result T

	status, body, err := fetchRequestBody(client, request)
	if err != nil {
		return result, err
	}

	if status != http.StatusOK {
		truncatedBody, _ := limitStringLength(string(body), 256)

		return result, fmt.Errorf(
			"unexpected status code %d for %s, response: %s",
			status,
			request.URL,
			truncatedBody,
		)
	}

	err = xml.Unmarshal(body, &result)
	if err != nil {
		return result, err
	}

	return result, nil
}

func decodeXmlFromRequestTask[T any](client requestDoer) func(*http.Request) (T, error) {
	return func(request *http.Request) (T, error) {
		return decodeXmlFromRequest[T](client, request)
	}
}

type workerPoolTask[I any, O any] struct {
	index  int
	input  I
	output O
	err    error
}

type workerPoolJob[I any, O any] struct {
	data    []I
	workers int
	task    func(I) (O, error)
	ctx     context.Context
}

const defaultNumWorkers = 10

func (job *workerPoolJob[I, O]) withWorkers(workers int) *workerPoolJob[I, O] {
	if workers == 0 {
		job.workers = defaultNumWorkers
	} else {
		job.workers = min(workers, len(job.data))
	}

	return job
}

func newJob[I any, O any](task func(I) (O, error), data []I) *workerPoolJob[I, O] {
	return &workerPoolJob[I, O]{
		workers: defaultNumWorkers,
		task:    task,
		data:    data,
		ctx:     context.Background(),
	}
}

func workerPoolDo[I any, O any](job *workerPoolJob[I, O]) ([]O, []error, error) {
	results := make([]O, len(job.data))
	errs := make([]error, len(job.data))

	if len(job.data) == 0 {
		return results, errs, nil
	}

	if len(job.data) == 1 {
		results[0], errs[0] = job.task(job.data[0])
		return results, errs, nil
	}

	tasksQueue := make(chan *workerPoolTask[I, O])
	resultsQueue := make(chan *workerPoolTask[I, O])

	var wg sync.WaitGroup

	for range job.workers {
		wg.Add(1)
		go func() {
			defer wg.Done()

			for t := range tasksQueue {
				t.output, t.err = job.task(t.input)
				resultsQueue <- t
			}
		}()
	}

	var err error

	go func() {
	loop:
		for i := range job.data {
			select {
			default:
				tasksQueue <- &workerPoolTask[I, O]{
					index: i,
					input: job.data[i],
				}
			case <-job.ctx.Done():
				err = job.ctx.Err()
				break loop
			}
		}

		close(tasksQueue)
		wg.Wait()
		close(resultsQueue)
	}()

	for task := range resultsQueue {
		errs[task.index] = task.err
		results[task.index] = task.output
	}

	return results, errs, err
}

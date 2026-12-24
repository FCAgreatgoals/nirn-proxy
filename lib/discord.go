package lib

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/sirupsen/logrus"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var client *http.Client

// discordURL is where requests are sent. DISCORD_URL overrides it, the name
// WelcomerTeam's fork chose, so the proxy can sit in front of a Discord
// simulator or a recording proxy.
var discordURL = "https://discord.com"

// SetDiscordURL changes where requests are sent. It takes a scheme and a
// host, with no path: the request path is appended as is.
func SetDiscordURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("DISCORD_URL must be http or https, got %q", raw)
	}
	if parsed.Host == "" || strings.Trim(parsed.Path, "/") != "" || parsed.RawQuery != "" {
		return fmt.Errorf("DISCORD_URL must be a scheme and a host only, got %q", raw)
	}
	discordURL = parsed.Scheme + "://" + parsed.Host
	return nil
}

// DiscordURL is where requests are sent.
func DiscordURL() string {
	return discordURL
}

var contextTimeout time.Duration

var peerClient = http.DefaultClient

var globalOverrideMap = make(map[string]uint)

// disableRestLimitDetection is on by default. The detection infers the global
// limit from /gateway/bot's max_concurrency (500, or 25 per unit), a heuristic
// Discord does not document and upstream itself called optimistic, planning to
// make disabling it "the only possible behavior". It also spends the
// /gateway/bot budget, measured at 2 requests per 5 seconds, which the bot's
// own shards need when they start.
var disableRestLimitDetection = true

type BotGatewayResponse struct {
	SessionStartLimit map[string]int `json:"session_start_limit"`
}

type BotUserResponse struct {
	Id       string `json:"id"`
	Username string `json:"username"`
	Discrim  string `json:"discriminator"`
}

const discordDialTimeout = 30 * time.Second

// peerDialTimeout is short because peers share a network: one that takes
// longer to connect is unreachable, and every request relayed to it waits.
const peerDialTimeout = 2 * time.Second

func createTransport(ip string, disableHttp2 bool, dialTimeout time.Duration) *http.Transport {
	dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		DialContext:       dialer.DialContext,
		ForceAttemptHTTP2: !disableHttp2,
		MaxIdleConns:      1000,
		// Everything goes to one host. Go keeps two connections to each by
		// default, and a burst opened a new one for nearly every request.
		MaxIdleConnsPerHost:   1000,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	if ip == "" {
		transport.Proxy = http.ProxyFromEnvironment
	} else {
		local := net.ParseIP(ip)
		if local == nil {
			panic("OUTBOUND_IP is not an IP address: " + ip)
		}
		dialer.LocalAddr = &net.TCPAddr{IP: local}
	}
	if disableHttp2 {
		transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	}
	return transport
}

// maxGlobalLimit bounds BOT_RATELIMIT_OVERRIDES: the window remembers when
// each request of the last second left.
const maxGlobalLimit = 100_000

func parseGlobalOverrides(overrides string) {
	// Format: "<bot_id>:<bot_global_limit>,<bot_id>:<bot_global_limit>
	for _, override := range strings.Split(overrides, ",") {
		override = strings.TrimSpace(override)
		if override == "" {
			continue
		}
		id, raw, _ := strings.Cut(override, ":")
		id = strings.TrimSpace(id)
		limit, err := strconv.Atoi(strings.TrimSpace(raw))
		if !IsSnowflake(id) || err != nil || limit < 1 || limit > maxGlobalLimit {
			panic(fmt.Sprintf("BOT_RATELIMIT_OVERRIDES: %q is not <bot id>:<requests per second>, from 1 to %d", override, maxGlobalLimit))
		}
		globalOverrideMap[id] = uint(limit)
	}
}

// keepRedirect hands a redirect to the client: followed here, it would turn a
// POST into a GET and hide the answer.
func keepRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func ConfigureDiscordHTTPClient(ip string, timeout time.Duration, disableHttp2 bool, globalOverrides string, disableRestDetection bool) {
	client = &http.Client{
		Transport:     createTransport(ip, disableHttp2, discordDialTimeout),
		Timeout:       max(90*time.Second, timeout),
		CheckRedirect: keepRedirect,
	}
	// A request relayed to its bucket's node may be held there by its
	// reserve for hours: the client's own request bounds it, not a timeout.
	// Neither OUTBOUND_IP nor HTTP_PROXY is meant for the peers, which share a
	// private network.
	peers := createTransport("", disableHttp2, peerDialTimeout)
	peers.Proxy = nil
	peerClient = &http.Client{Transport: peers, CheckRedirect: keepRedirect}

	contextTimeout = timeout

	disableRestLimitDetection = disableRestDetection

	parseGlobalOverrides(globalOverrides)
}

func GetBotGlobalLimit(token string, user *BotUserResponse) (uint, error) {
	if token == "" {
		return math.MaxUint32, nil
	}

	if user != nil {
		limitOverride, ok := globalOverrideMap[user.Id]
		if ok {
			return limitOverride, nil
		}
	}

	if HasAuthPrefix(token, "Bearer") {
		return 50, nil
	}

	if HasAuthPrefix(token, "Basic") {
		return 50, nil
	}

	if disableRestLimitDetection {
		return 50, nil
	}

	bot, err := doDiscordReq(context.Background(), "/api/v9/gateway/bot", "GET", nil, 0, map[string][]string{"Authorization": {token}}, "")

	if err != nil {
		return 0, err
	}

	defer bot.Body.Close()

	if bot.StatusCode == 401 {
		// In case a 401 is encountered, we return math.MaxUint32 to allow requests through to fail fast
		return math.MaxUint32, errInvalidToken
	}

	var s BotGatewayResponse
	if bot.StatusCode == 200 {
		err = json.NewDecoder(bot.Body).Decode(&s)
	}
	if bot.StatusCode != 200 || err != nil {
		// The bot is not at fault: it gets the documented limit.
		logger.WithFields(logrus.Fields{"status": bot.StatusCode, "error": err}).Warn("Could not detect the global limit, using 50")
		return 50, nil
	}

	concurrency := s.SessionStartLimit["max_concurrency"]

	if concurrency == 1 {
		return 50, nil
	} else {
		if 25*concurrency > 500 {
			return uint(25 * concurrency), nil
		}
		return 500, nil
	}
}

func GetBotUser(token string) (*BotUserResponse, error) {
	if token == "" {
		return nil, errors.New("no token provided")
	}

	ctx, cancel := context.WithTimeout(context.Background(), contextTimeout)
	defer cancel()
	bot, err := doDiscordReq(ctx, "/api/v9/users/@me", "GET", nil, 0, map[string][]string{"Authorization": {token}}, "")
	if err != nil {
		return nil, err
	}
	defer bot.Body.Close()
	trackInvalidRequest(bot.StatusCode, bot.Header.Get("x-ratelimit-scope"), "Internal", "/users/@me")

	switch {
	case bot.StatusCode == 401:
		return nil, errInvalidToken
	case bot.StatusCode == 429:
		if _, _, wait, global, err := parseHeaders(&bot.Header, true); err == nil && global {
			return nil, &globalLimitError{wait}
		}
		return nil, errors.New("429 on users/@me")
	case bot.StatusCode != 200:
		return nil, fmt.Errorf("%d on users/@me", bot.StatusCode)
	}

	var s BotUserResponse
	if err := json.NewDecoder(bot.Body).Decode(&s); err != nil {
		return nil, err
	}
	if s.Id == "" {
		return nil, errors.New("no user id on users/@me")
	}
	return &s, nil
}

// doDiscordReq sends a request to Discord. length is the size of body when the
// client announced it: left out, the body would go chunked, which costs
// nothing to spare whatever sits between here and Discord.
func doDiscordReq(ctx context.Context, path string, method string, body io.ReadCloser, length int64, header http.Header, query string) (*http.Response, error) {
	discordReq, err := http.NewRequestWithContext(ctx, method, discordURL+withQuery(path, query), body)
	if err != nil {
		return nil, err
	}

	discordReq.Header = header
	if length > 0 {
		discordReq.ContentLength = length
	}
	startTime := time.Now()
	discordResp, err := client.Do(discordReq)
	err = redactURLError(err, path)

	identifier := ctx.Value("identifier")
	if identifier == nil {
		// Queues always have an identifier, if there's none in the context, we called the method from outside a queue
		identifier = "Internal"
	}

	if err == nil {
		route := GetMetricsPath(path)
		status := discordResp.Status
		method := discordResp.Request.Method
		elapsed := time.Since(startTime).Seconds()

		if discordResp.StatusCode == 429 {
			if discordResp.Header.Get("x-ratelimit-scope") == "shared" {
				status = "429 Shared"
			}
		}

		RequestHistogram.WithLabelValues(method, status, route, identifier.(string)).Observe(elapsed)
	}
	return discordResp, err
}

func ProcessRequest(ctx context.Context, item *QueueItem) (*http.Response, error) {
	req := item.Req
	res := *item.Res

	ctx, cancel := context.WithTimeout(ctx, contextTimeout)
	defer cancel()
	// The path as the client encoded it. Rebuilding the URL from the decoded
	// path turned the "#" of a keycap emoji into a fragment, and the reaction
	// request reached Discord truncated to ".../reactions/".
	// The reserve is for this proxy alone: Discord never sees it.
	header := req.Header.Clone()
	header.Del(reserveKey)
	header.Del(maxWaitKey)
	readableEncoding(header)
	dropHopByHop(header)
	discordResp, err := doDiscordReq(ctx, req.URL.EscapedPath(), req.Method, req.Body, req.ContentLength, header, req.URL.RawQuery)

	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			res.WriteHeader(408)
		} else {
			res.WriteHeader(500)
		}
		_, _ = res.Write([]byte(err.Error()))
		return nil, err
	}

	if logger.IsLevelEnabled(logrus.DebugLevel) {
		logger.WithFields(logrus.Fields{
			"method": req.Method,
			"path":   redactPath(req.URL.Path),
			"status": discordResp.Status,
			// TODO: Remove this when 429s are not a problem anymore
			"discordBucket": discordResp.Header.Get("x-ratelimit-bucket"),
		}).Debug("Discord request")
	}

	// Its headers count even if its body is cut off or its client gone:
	// the limits Discord announced hold all the same.
	if err := CopyResponseToResponseWriter(discordResp, item.Res); err != nil {
		logger.WithFields(logrus.Fields{"function": "CopyResponseToResponseWriter", "path": redactPath(req.URL.Path)}).Warn(redactURLError(err, req.URL.Path))
	}

	return discordResp, nil
}

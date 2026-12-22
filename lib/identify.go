package lib

import (
	"encoding/base64"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// Identifying a bot, GET /users/@me with its token, gives the id its global
// limit is counted under and the name its metrics carry. It must not be what
// stops the bot: when Discord cannot answer, the token itself carries the id.

var errInvalidToken = errors.New("invalid token - nirn-proxy")

// tokenLockFor is how long a token Discord refused with a 401 is answered 401
// here, sparing the IP an invalid request each time. Upstream locked it until
// the proxy restarted: one 401 of Discord's own making, as its incidents
// bring, took a bot down for good. One request in this long costs little.
const tokenLockFor = 30 * time.Second

func lockToken(until *int64) {
	atomic.StoreInt64(until, time.Now().Add(tokenLockFor).UnixNano())
}

func tokenLocked(until *int64) bool {
	return time.Now().UnixNano() < atomic.LoadInt64(until)
}

// refusedTokens are the tokens Discord did not know when asked who they are:
// they get no queue, only a 401, until their time is up.
type refusedTokens struct {
	mu    sync.Mutex
	until map[string]time.Time
}

func (r *refusedTokens) add(token string, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.until == nil {
		r.until = make(map[string]time.Time)
	}
	for t, until := range r.until {
		if !now.Before(until) {
			delete(r.until, t)
		}
	}
	r.until[token] = now.Add(tokenLockFor)
}

func (r *refusedTokens) has(token string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return now.Before(r.until[token])
}

// identifyBot finds the bot a token belongs to. A global 429 locks
// globalLocked, for the queue about to be created. It fails when Discord
// refuses the token, or when neither Discord nor the token names the bot.
func identifyBot(token string, globalLocked *int64) (*BotUserResponse, error) {
	user, err := GetBotUser(token)
	if err == nil {
		return user, nil
	}
	var limited *globalLimitError
	switch {
	case errors.Is(err, errInvalidToken):
		if EnvGet("DISABLE_401_LOCK", "false") != "true" {
			return nil, err
		}
	case errors.As(err, &limited):
		lockGlobal(globalLocked, time.Now().Add(limited.wait))
	}
	id := botIDFromToken(token)
	if id == "" {
		return nil, err
	}
	logger.WithField("function", "identifyBot").WithField("botId", id).Warn(err)
	return &BotUserResponse{Id: id, Username: id, Discrim: "0"}, nil
}

// globalLimitError is a global 429 met while identifying a bot.
type globalLimitError struct{ wait time.Duration }

func (e *globalLimitError) Error() string { return "429 on users/@me, global" }

// botIDFromToken reads the bot's user id from the first part of its token, or
// returns nothing.
func botIDFromToken(token string) string {
	for _, prefix := range []string{"Bot", "bot"} {
		if HasAuthPrefix(token, prefix) {
			token = token[len(prefix)+1:]
			break
		}
	}
	head := token
	for i := range token {
		if token[i] == '.' {
			head = token[:i]
			break
		}
	}
	raw, err := base64.RawStdEncoding.DecodeString(trimPadding(head))
	if err != nil || !IsSnowflake(string(raw)) {
		return ""
	}
	return string(raw)
}

func trimPadding(s string) string {
	for len(s) > 0 && s[len(s)-1] == '=' {
		s = s[:len(s)-1]
	}
	return s
}

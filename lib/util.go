package lib

import (
	"hash/crc64"
	"strconv"
	"strings"
	"time"
)

var table = crc64.MakeTable(crc64.ISO)

func HashCRC64(data string) uint64 {
	h := crc64.New(table)
	h.Write([]byte(data))
	return h.Sum64()
}

const EpochDiscord = 1420070400000

func GetSnowflakeCreatedAt(snowflake string) (time.Time, error) {
	parsedId, err := strconv.ParseUint(snowflake, 10, 64)
	if err != nil {
		return time.Now(), err
	}
	epoch := (parsedId >> uint64(22)) + EpochDiscord
	return time.Unix(int64(epoch)/1000, 0), nil
}

// HasAuthPrefix checks if the provided authorization header value starts with the
// given scheme. Comparison is performed case-insensitively and requires the
// scheme to be followed by at least one space as mandated by RFC 7235.
func HasAuthPrefix(token, scheme string) bool {
	if len(token) <= len(scheme) {
		return false
	}

	if !strings.EqualFold(token[:len(scheme)], scheme) {
		return false
	}

	switch token[len(scheme)] {
	case ' ', '\t':
		return true
	default:
		return false
	}
}

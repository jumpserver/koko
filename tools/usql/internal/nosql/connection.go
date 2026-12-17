package nosql

import (
	"errors"
	"strings"

	"github.com/redis/go-redis/v9"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver"
)

// IsAuthenticationError identifies a native server rejection during login.
func IsAuthenticationError(err error) bool {
	var mongoReply mongo.ServerError
	var mongoHandshake driver.Error
	if errors.As(err, &mongoReply) && mongoReply.HasErrorCode(18) ||
		errors.As(err, &mongoHandshake) && mongoHandshake.Code == 18 {
		return true
	}
	var redisReply redis.Error
	if errors.As(err, &redisReply) {
		code, _, _ := strings.Cut(redisReply.Error(), " ")
		return code == "WRONGPASS" || code == "NOAUTH"
	}
	return false
}

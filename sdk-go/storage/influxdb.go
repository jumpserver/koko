package storage

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/influxdata/influxdb-client-go/v2"
	influxhttp "github.com/influxdata/influxdb-client-go/v2/api/http"

	"github.com/jumpserver/koko/sdk-go/logger"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

type InfluxdbStorage struct {
	ServerURL   string
	AuthToken   string
	Bucket      string
	Measurement string
}

func NewInfluxdbClient(serverURL, authToken string) influxdb2.Client {
	return influxdb2.NewClient(serverURL, authToken)
}

func (influx InfluxdbStorage) BulkSave(commands []*model.Command) (err error) {
	client := NewInfluxdbClient(influx.ServerURL, influx.AuthToken)
	defer client.Close()
	writeAPI := client.WriteAPIBlocking("", influx.Bucket)
	for i, item := range commands {
		tags := map[string]string{
			"session":     item.SessionID,
			"orgId":       item.OrgID,
			"input":       item.Input,
			"output":      item.Output,
			"account":     item.Account,
			"user":        item.User,
			"asset":       item.Server,
			"riskLevel":   strconv.Itoa(int(item.RiskLevel)),
			"timeStamp":   strconv.FormatInt(item.Timestamp, 10),
			"dateCreated": item.DateCreated.String(),
		}
		itemBytes, _ := json.Marshal(item)
		field := map[string]interface{}{
			"value": string(itemBytes),
		}
		p := influxdb2.NewPoint(influx.Measurement, tags, field, item.DateCreated)
		if err := writeAPI.WritePoint(context.Background(), p); err != nil {
			// Earlier points were acknowledged. The tail has not been sent.
			failed := commands[i+1:]
			var response *influxhttp.Error
			var status int
			if errors.As(err, &response) {
				status = response.StatusCode
			}
			if service.CommandWriteRejected(status, err) {
				failed = commands[i:]
			}
			logger.Errorf("InfluxDB command write failed after %d points (HTTP %d)", i, status)
			return &PartialBulkError{Stored: i, Failed: failed}
		}
	}
	return
}

func (influx InfluxdbStorage) TypeName() string {
	return "influxdb"
}

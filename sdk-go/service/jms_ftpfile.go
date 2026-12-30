package service

import (
	"errors"
	"fmt"
	"net/http"
)

func (s *JMService) UploadFTPFile(fid, file string) error {
	var res struct {
		URL     string `json:"url"`
		HasFile bool   `json:"has_file"`
	}
	url := fmt.Sprintf(FTPLogFileURL, fid)
	if err := s.authClient.PostAuditFile(url, file, &res); err != nil {
		return err
	}
	if res.URL == "" || !res.HasFile {
		return errors.New("FTP file upload was not confirmed")
	}
	return nil
}

func (s *JMService) FinishFTPFile(fid string) error {
	data := map[string]bool{"has_file": true}
	url := fmt.Sprintf(FTPLogUpdateURL, fid)
	var result struct {
		HasFile bool `json:"has_file"`
	}
	resp, err := s.authClient.Patch(url, data, &result)
	if resp != nil && resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if err != nil {
		return err
	}
	if !result.HasFile {
		return errors.New("FTP file notification was not confirmed")
	}
	return nil
}

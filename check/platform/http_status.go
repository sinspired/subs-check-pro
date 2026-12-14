package platform

import "fmt"

// RetryableHTTPError 表示可通过重试恢复的 HTTP 状态。
type RetryableHTTPError struct {
	Service string
	Status  int
}

func (e *RetryableHTTPError) Error() string {
	return fmt.Sprintf("%s returned HTTP %d", e.Service, e.Status)
}

func retryableHTTPError(service string, status int) error {
	if status == 408 || status == 429 || status >= 500 {
		return &RetryableHTTPError{Service: service, Status: status}
	}
	return fmt.Errorf("%s returned HTTP %d", service, status)
}

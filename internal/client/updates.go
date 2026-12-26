package client

import (
	"context"

	"github.com/Hinkolas/skali/internal/updates"
)

func (c *Client) UpdateStatus(ctx context.Context) (*updates.Status, error) {
	var result updates.Status
	err := c.do(ctx, "GET", "/v1/system/updates", nil, &result)
	return &result, err
}

func (c *Client) ScanUpdates(ctx context.Context) (*updates.Status, error) {
	var result updates.Status
	err := c.do(ctx, "POST", "/v1/system/updates/scan", nil, &result)
	return &result, err
}

func (c *Client) ApplyUpdate(ctx context.Context, target, approval string) (*updates.Status, error) {
	var result updates.Status
	body := map[string]string{"version": target}
	if approval != "" {
		body["approval"] = approval
	}
	err := c.do(ctx, "POST", "/v1/system/updates/apply", body, &result)
	return &result, err
}

func (c *Client) ResumeUpdate(ctx context.Context, approval string) (*updates.Status, error) {
	var result updates.Status
	var body any
	if approval != "" {
		body = map[string]string{"approval": approval}
	}
	err := c.do(ctx, "POST", "/v1/system/updates/resume", body, &result)
	return &result, err
}

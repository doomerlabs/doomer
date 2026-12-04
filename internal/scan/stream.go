package scan

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

var errModelIdle = errors.New("model stream idle")

// Use a sliding deadline based on model output. SSE keepalives and metadata
// do not show that the model is still generating.
func modelIdleContext(ctx context.Context, idle time.Duration) (context.Context, func(), context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	started := time.Now()
	var lastOutput atomic.Int64
	timer := time.NewTimer(idle)
	go func() {
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				left := idle - (time.Since(started) - time.Duration(lastOutput.Load()))
				if left <= 0 {
					cancel(errModelIdle)
					return
				}
				timer.Reset(left)
			}
		}
	}()
	return ctx, func() { lastOutput.Store(int64(time.Since(started))) }, func() { cancel(nil) }
}

func (m *Model) streamCompletion(ctx context.Context, messages []message, tokenLimit int, idle time.Duration, onOutput func()) (string, error) {
	stream, markOutput, stop := modelIdleContext(ctx, idle)
	defer stop()
	receivedOutput := false
	streamError := func(err error) error {
		if errors.Is(context.Cause(stream), errModelIdle) {
			if receivedOutput {
				return fmt.Errorf("Quick model stopped streaming output for %s", idle)
			}
			return fmt.Errorf("Quick model sent no output for %s", idle)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	request, err := m.completionRequest(stream, messages, nil, tokenLimit, true)
	if err != nil {
		return "", err
	}
	request.Header.Set("Accept", "text/event-stream")
	response, err := m.http.Do(request)
	if err != nil {
		return "", streamError(modelRequestError("Quick model stream request failed", err))
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("Quick model request failed (HTTP %d)", response.StatusCode)
	}
	if contentType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type")); contentType != "text/event-stream" {
		return "", fmt.Errorf("Quick model did not return an event stream")
	}

	lines := bufio.NewScanner(io.LimitReader(response.Body, 16<<20))
	lines.Buffer(make([]byte, 4096), 512<<10)
	var answer, event strings.Builder
	for lines.Scan() {
		line := lines.Text()
		if line != "" {
			if data, ok := strings.CutPrefix(line, "data:"); ok {
				if event.Len() > 0 {
					event.WriteByte('\n')
				}
				event.WriteString(strings.TrimPrefix(data, " "))
				if event.Len() > 512<<10 {
					return "", fmt.Errorf("Quick model stream event exceeds its size limit")
				}
			}
			continue
		}
		if event.Len() == 0 {
			continue
		}
		data := event.String()
		event.Reset()
		if data == "[DONE]" {
			break
		}
		var chunk struct {
			Error   json.RawMessage `json:"error"`
			Choices []struct {
				Index  int    `json:"index"`
				Finish string `json:"finish_reason"`
				Delta  struct {
					Role      string     `json:"role"`
					Content   string     `json:"content"`
					Reasoning string     `json:"reasoning_content"`
					ToolCalls []toolCall `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(data), &chunk) != nil || len(chunk.Choices) > 1 {
			return "", fmt.Errorf("invalid Quick model stream event")
		}
		if len(chunk.Error) != 0 && string(chunk.Error) != "null" {
			return "", fmt.Errorf("Quick model stream returned a provider error")
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		choice := chunk.Choices[0]
		delta := choice.Delta
		if choice.Index != 0 || delta.Role != "" && delta.Role != "assistant" || len(delta.ToolCalls) != 0 {
			return "", fmt.Errorf("Quick model returned an unexpected explanation stream event")
		}
		if delta.Content != "" || delta.Reasoning != "" {
			markOutput()
			if !receivedOutput && onOutput != nil {
				onOutput()
			}
			receivedOutput = true
		}
		if answer.Len()+len(delta.Content) > 512<<10 {
			return "", fmt.Errorf("Quick model stream answer exceeds its size limit")
		}
		answer.WriteString(delta.Content)
		if choice.Finish != "" {
			if err := checkCompletionFinish(choice.Finish, tokenLimit); err != nil {
				return "", err
			}
			if choice.Finish != "stop" {
				return "", fmt.Errorf("Quick model returned an unexpected explanation finish reason")
			}
			return answer.String(), nil
		}
	}
	if err := lines.Err(); err != nil {
		return "", streamError(modelRequestError("Quick model stream read failed", err))
	}
	return "", streamError(fmt.Errorf("Quick model stream ended before the explanation completed"))
}

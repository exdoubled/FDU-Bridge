package authchallenge

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"time"
)

const defaultCaptchaTimeout = 5 * time.Minute

type CLIOptions struct {
	Input          io.Reader
	Output         io.Writer
	CaptchaTimeout time.Duration
}

type CLIHandler struct {
	ctx            context.Context
	input          *bufio.Reader
	output         io.Writer
	captchaTimeout time.Duration
	mu             sync.Mutex
}

func NewCLIHandler(options CLIOptions) *CLIHandler {
	return newCLIHandler(context.Background(), options)
}

func newCLIHandler(ctx context.Context, options CLIOptions) *CLIHandler {
	input := options.Input
	if input == nil {
		input = os.Stdin
	}
	output := options.Output
	if output == nil {
		output = os.Stdout
	}
	timeout := options.CaptchaTimeout
	if timeout <= 0 {
		timeout = defaultCaptchaTimeout
	}
	return &CLIHandler{
		ctx:            ctx,
		input:          bufio.NewReader(input),
		output:         output,
		captchaTimeout: timeout,
	}
}

func (h *CLIHandler) HandleCodeChallenge(challenge CodeChallenge) (CodeResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if challenge.CanSkipSecondaryAuth {
		_, _ = fmt.Fprintln(h.output, "Tips: Add prefix '$' to skip secondary authentication")
	}
	input, err := h.readLine(challenge.Message)
	if err != nil {
		return CodeResponse{}, err
	}
	response := CodeResponse{Code: strings.TrimSpace(input)}
	if challenge.CanSkipSecondaryAuth {
		if code, found := strings.CutPrefix(response.Code, "$"); found {
			response.Code = strings.TrimSpace(code)
			response.SkipSecondaryAuth = true
		}
	}
	if response.Code == "" {
		return CodeResponse{}, fmt.Errorf("authentication code is empty")
	}
	return response, nil
}

func (h *CLIHandler) HandleTextCaptcha(challenge TextCaptchaChallenge) (TextCaptchaResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if challenge.OutputPath == "" {
		return TextCaptchaResponse{}, fmt.Errorf("text captcha output path is empty")
	}
	if err := os.WriteFile(challenge.OutputPath, challenge.Image, 0644); err != nil {
		return TextCaptchaResponse{}, fmt.Errorf("write captcha image: %w", err)
	}
	code, err := h.readLine(challenge.Message)
	if err != nil {
		return TextCaptchaResponse{}, err
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return TextCaptchaResponse{}, fmt.Errorf("captcha code is empty")
	}
	return TextCaptchaResponse{Code: code}, nil
}

func (h *CLIHandler) HandleClickCaptcha(challenge ClickCaptchaChallenge) (ClickCaptchaResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if challenge.OutputPath == "" {
		return serveCaptchaInBrowser(h.ctx, challenge.Image, h.captchaTimeout, h.output)
	}
	if err := os.WriteFile(challenge.OutputPath, challenge.Image, 0644); err != nil {
		return ClickCaptchaResponse{}, fmt.Errorf("write captcha image: %w", err)
	}
	raw, err := h.readLine(challenge.Message)
	if err != nil {
		return ClickCaptchaResponse{}, err
	}
	return parseClickCaptchaResponse(raw)
}

func (h *CLIHandler) HandleExternalLogin(challenge ExternalLoginChallenge) (ExternalLoginResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if challenge.Kind == ExternalLoginOAuth2 && challenge.CallbackURL != "" {
		interruptCtx, stop := signal.NotifyContext(h.ctx, os.Interrupt)
		defer stop()
		ctx, cancel := context.WithTimeout(interruptCtx, 5*time.Minute)
		callback, err := captureBrowserLogin(ctx, challenge.LoginURL, challenge.CallbackURL, challenge.DialContext, h.output)
		interrupted := interruptCtx.Err() != nil
		cancel()
		stop()
		if err == nil {
			return ExternalLoginResponse{CallbackURL: callback}, nil
		}
		if interrupted {
			return ExternalLoginResponse{}, fmt.Errorf("browser login cancelled")
		}
		_, _ = fmt.Fprintf(h.output, "Automatic browser login unavailable: %v\nUse the manual callback method below, or restart to retry.\n", err)
	}
	if challenge.LoginURL != "" {
		_, _ = fmt.Fprintf(h.output, "Visit %s to login, and catch the callback url\n", challenge.LoginURL)
	}
	callback, err := h.readLine(challenge.Message)
	if err != nil {
		return ExternalLoginResponse{}, err
	}
	callback = strings.TrimSpace(callback)
	if callback == "" {
		return ExternalLoginResponse{}, fmt.Errorf("callback URL is empty")
	}
	return ExternalLoginResponse{CallbackURL: callback}, nil
}

func (h *CLIHandler) readLine(message string) (string, error) {
	if err := h.ctx.Err(); err != nil {
		return "", err
	}
	if message != "" {
		_, _ = fmt.Fprint(h.output, message)
		if !strings.HasSuffix(message, " ") {
			_, _ = fmt.Fprint(h.output, " ")
		}
	}
	// A terminal read may not support deadlines. On shutdown let the caller
	// finish cleanup without closing the process's stdin or waiting for input.
	var line string
	var err error
	done := make(chan struct{})
	go func() {
		line, err = h.input.ReadString('\n')
		close(done)
	}()
	select {
	case <-h.ctx.Done():
		return "", h.ctx.Err()
	case <-done:
	}
	if err != nil && !(err == io.EOF && len(line) > 0) {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func parseClickCaptchaResponse(raw string) (ClickCaptchaResponse, error) {
	var object struct {
		Coordinates [][]int `json:"coordinates"`
		Width       int     `json:"width"`
		Height      int     `json:"height"`
	}
	if json.Unmarshal([]byte(raw), &object) == nil && len(object.Coordinates) > 0 {
		response, err := pointsFromCoordinates(object.Coordinates)
		if err != nil {
			return ClickCaptchaResponse{}, err
		}
		response.Width = object.Width
		response.Height = object.Height
		return response, nil
	}

	var points []Point
	if json.Unmarshal([]byte(raw), &points) == nil && len(points) > 0 {
		return validatePoints(points)
	}

	var coordinates [][]int
	if json.Unmarshal([]byte(raw), &coordinates) == nil && len(coordinates) > 0 {
		return pointsFromCoordinates(coordinates)
	}
	return ClickCaptchaResponse{}, fmt.Errorf("unsupported click captcha response format")
}

func pointsFromCoordinates(coordinates [][]int) (ClickCaptchaResponse, error) {
	points := make([]Point, 0, len(coordinates))
	for _, coordinate := range coordinates {
		if len(coordinate) != 2 {
			return ClickCaptchaResponse{}, fmt.Errorf("invalid click captcha coordinate")
		}
		points = append(points, Point{X: coordinate[0], Y: coordinate[1]})
	}
	return validatePoints(points)
}

func validatePoints(points []Point) (ClickCaptchaResponse, error) {
	if len(points) == 0 {
		return ClickCaptchaResponse{}, fmt.Errorf("click captcha response is empty")
	}
	return ClickCaptchaResponse{Points: points}, nil
}

package main

import (
	"bytes"
	"io"
	"log/slog"
	"os"
)

func configureLogging() {
	var output io.Writer = os.Stderr
	if logColorEnabled() {
		output = colorLogWriter{output}
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(output, nil)))
}

func logColorEnabled() bool {
	switch os.Getenv("LOSA_LOG_COLOR") {
	case "always":
		return true
	case "never":
		return false
	}
	if _, disabled := os.LookupEnv("NO_COLOR"); disabled || os.Getenv("TERM") == "dumb" {
		return false
	}
	info, err := os.Stderr.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

type colorLogWriter struct{ output io.Writer }

func (w colorLogWriter) Write(line []byte) (int, error) {
	// slog.TextHandler writes the level before the message and its attributes.
	const key = " level="
	start := bytes.Index(line, []byte(key))
	if start == -1 {
		return w.output.Write(line)
	}
	start += len(key)
	length := bytes.IndexByte(line[start:], ' ')
	if length == -1 {
		return w.output.Write(line)
	}
	end := start + length
	var color string
	switch string(line[start:end]) {
	case "INFO":
		color = "\x1b[36m"
	case "WARN":
		color = "\x1b[33m"
	case "ERROR":
		color = "\x1b[31m"
	default:
		return w.output.Write(line)
	}
	colored := make([]byte, 0, len(line)+len(color)+4)
	colored = append(colored, line[:start]...)
	colored = append(colored, color...)
	colored = append(colored, line[start:end]...)
	colored = append(colored, "\x1b[0m"...)
	colored = append(colored, line[end:]...)
	if _, err := w.output.Write(colored); err != nil {
		return 0, err
	}
	return len(line), nil
}

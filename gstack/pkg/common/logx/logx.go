package logx

import (
	"context"
	"log/slog"
	"os"
	"strings"
)

func Setup(level, service string) {
	lvl := slog.LevelInfo
	switch strings.ToLower(level) {
	case "debug", "trace":
		lvl = slog.LevelDebug
	case "warning", "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	case "info":
		lvl = slog.LevelInfo
	}
	h := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: lvl,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			switch a.Key {
			case slog.TimeKey:
				if t, ok := a.Value.Any().(interface{ Format(string) string }); ok {
					return slog.String("time", t.Format("2006-01-02 15:04:05.000"))
				}
			case slog.LevelKey:
				return slog.String("level", strings.ToUpper(a.Value.String()))
			}
			return a
		},
	})
	slog.SetDefault(slog.New(h).With("svc", service))
	slog.SetLogLoggerLevel(lvl)
}

func Info(msg string, args ...any)  { slog.Info(msg, args...) }
func Debug(msg string, args ...any) { slog.Debug(msg, args...) }
func Warn(msg string, args ...any)  { slog.Warn(msg, args...) }
func Error(msg string, args ...any) { slog.Error(msg, args...) }

func From(ctx context.Context) *slog.Logger { return slog.Default() }

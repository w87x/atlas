package config

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	sections map[string]map[string]string
}

func New() *Config {
	return &Config{sections: map[string]map[string]string{}}
}

func (c *Config) set(section, key, value string) {
	section = strings.ToLower(strings.TrimSpace(section))
	if section == "" {
		section = "default"
	}
	key = strings.ToLower(strings.TrimSpace(key))
	if c.sections[section] == nil {
		c.sections[section] = map[string]string{}
	}
	c.sections[section][key] = value
}

func (c *Config) Get(section, key, def string) string {
	section = strings.ToLower(strings.TrimSpace(section))
	key = strings.ToLower(strings.TrimSpace(key))
	if s, ok := c.sections[section]; ok {
		if v, ok := s[key]; ok && v != "" {
			return v
		}
	}
	if s, ok := c.sections["default"]; ok {
		if v, ok := s[key]; ok && v != "" {
			return v
		}
	}
	return def
}

func (c *Config) GetInt(section, key string, def int) int {
	v := c.Get(section, key, "")
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func (c *Config) GetBool(section, key string, def bool) bool {
	v := strings.ToLower(c.Get(section, key, ""))
	if v == "" {
		return def
	}
	switch v {
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	}
	return def
}

func (c *Config) Section(name string) map[string]string {
	out := map[string]string{}
	for k, v := range c.sections[strings.ToLower(name)] {
		out[k] = v
	}
	return out
}

func (c *Config) Sections() []string {
	var names []string
	for s := range c.sections {
		names = append(names, s)
	}
	return names
}

func stripComment(line string) string {
	for _, p := range []string{"#", ";"} {
		if i := strings.IndexAny(line, p); i >= 0 {
			line = line[:i]
		}
	}
	return line
}

func readINI(r io.Reader, c *Config) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	section := "default"
	for sc.Scan() {
		line := strings.TrimSpace(stripComment(sc.Text()))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			if section == "" {
				section = "default"
			}
			continue
		}
		sepIdx := strings.IndexAny(line, "=:")
		if sepIdx < 1 {
			continue
		}
		key := strings.TrimSpace(line[:sepIdx])
		val := strings.TrimSpace(line[sepIdx+1:])
		val = strings.Trim(val, `"'`)
		if len(val) >= 2 && (strings.HasPrefix(val, `"`) || strings.HasPrefix(val, "'")) {
		}
		c.set(section, key, val)
	}
	return sc.Err()
}

func FromFile(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	c := New()
	if err := readINI(f, c); err != nil {
		return nil, err
	}
	return c, nil
}

func Load(paths []string) (*Config, error) {
	c := New()
	for _, p := range paths {
		sub, err := FromFile(p)
		if err != nil {
			return nil, fmt.Errorf("config %s: %w", p, err)
		}
		for _, s := range sub.Sections() {
			for k, v := range sub.Section(s) {
				if s == "default" {
					c.set("default", k, v)
				} else {
					c.set(s, k, v)
				}
			}
		}
	}
	return c, nil
}

type Flags struct {
	ConfigFiles []string
	Args        []string
	Help        bool
}

func ParseFlags(serviceName string, args []string) (*Flags, error) {
	fs := flag.NewFlagSet(serviceName, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var files multiFlag
	fs.Var(&files, "config-file", "path to INI config file (repeatable)")
	help := fs.Bool("help", false, "show help")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	return &Flags{ConfigFiles: files, Args: fs.Args(), Help: *help}, nil
}

func (f *Flags) MustLoad() (*Config, error) {
	defs := os.Getenv("GSTACK_CONFIG")
	files := f.ConfigFiles
	if len(files) == 0 && defs != "" {
		files = strings.Split(defs, ":")
	}
	if len(files) == 0 {
		files = []string{"/etc/gstack/" + serviceNameFromEnv() + ".conf"}
	}
	return Load(files)
}

type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

func ParseIntDefault(s string, def int) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return def
	}
	return n
}

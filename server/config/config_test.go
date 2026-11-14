package config

import "testing"

func TestConfigParsing(t *testing.T) {
	conf, err := ParseConfig("config.example.ini")
	if err != nil {
		t.Fatalf("%v\n", err)
	}

	t.Log(conf)
}

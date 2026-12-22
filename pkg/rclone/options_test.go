package rclone

import (
	"strings"
	"testing"
)

func TestValidateOptions(t *testing.T) {
	const s3Config = "[store]\ntype = s3\nprovider = Minio\nendpoint = http://minio.example.com:9000\n"
	for _, tc := range []struct {
		name       string
		remote     string
		configData string
		flags      map[string]string
		ok         bool
	}{
		{"on-the-fly s3", "s3", "", map[string]string{"s3-provider": "Minio", "s3-endpoint": "http://minio:9000", "vfs-cache-mode": "full"}, true},
		{"flag spellings", "s3", "", map[string]string{"S3_ACCESS_KEY_ID": "x", "--dir-cache-time": "5s", "umask": "022"}, true},
		{"gcs by prefix", "gcs", "", map[string]string{"gcs-project-number": "1"}, true},
		{"config remote", "store", s3Config, nil, true},
		{"crypt over config remote", "secret", s3Config + "[secret]\ntype = crypt\nremote = store:bucket\npassword = x\n", nil, true},
		{"crypt over on-the-fly", "crypt", "", map[string]string{"crypt-remote": ":s3:bucket", "crypt-password": "x"}, true},

		{"local remote", "local", "", nil, false},
		{"alias remote", "a", "[a]\ntype = alias\nremote = /etc\n", nil, false},
		{"connection string remote", "s3,endpoint=http://169.254.169.254", "", nil, false},
		{"remote with colon", "s3:x", "", nil, false},
		{"unknown section key", "store", s3Config + "env_auth = true\n", nil, false},
		{"section key with dashes", "store", s3Config + "env-auth = true\n", nil, false},
		{"config without section", "store", "type = s3\n", nil, false},
		{"malformed config line", "store", s3Config + "garbage\n", nil, false},
		// rclone reads type = local from this one, as it matches keys case-sensitively
		{"upper case key", "x", "[x]\ntype = local\nTYPE = s3\n", nil, false},
		{"backquoted value", "store", s3Config + "region = `x`\n", nil, false},
		{"triple quoted value", "store", s3Config + "region = \"\"\"x\"\"\"\n", nil, false},
		{"value reference", "store", s3Config + "region = %(provider)s\n", nil, false},
		{"crypt over local path", "c", "[c]\ntype = crypt\nremote = /etc\n", nil, false},
		{"crypt over connection string", "crypt", "", map[string]string{"crypt-remote": ":s3,env_auth=true:bucket"}, false},
		{"crypt over unknown remote", "crypt", "", map[string]string{"crypt-remote": "nope:bucket"}, false},
		{"crypt over crypt", "c1", "[c1]\ntype = crypt\nremote = c2:\n[c2]\ntype = crypt\nremote = c1:\n", nil, false},
		{"env auth flag", "s3", "", map[string]string{"s3-env-auth": "true"}, false},
		{"env auth underscores", "s3", "", map[string]string{"s3_env_auth": "true"}, false},
		{"cache dir", "s3", "", map[string]string{"cache-dir": "/"}, false},
		{"log file", "s3", "", map[string]string{"log-file": "/etc/cron.d/x"}, false},
		{"password command", "s3", "", map[string]string{"password-command": "sh"}, false},
		{"config env remote", "s3", "", map[string]string{"config-x-type": "local"}, false},
		{"ftp trust pasv ip", "ftp", "", map[string]string{"ftp-trust-pasv-ip": "true"}, false},
		{"sftp ssh", "sftp", "", map[string]string{"sftp-ssh": "sh -c id"}, false},
		{"sftp key file", "sftp", "", map[string]string{"sftp-key-file": "/etc/shadow"}, false},
		{"webdav unix socket", "webdav", "", map[string]string{"webdav-unix-socket": "/run/containerd/containerd.sock"}, false},
		{"fuse option", "s3", "", map[string]string{"option": "allow_root"}, false},
		{"local option", "s3", "", map[string]string{"local-no-check-updated": "true"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateOptions(tc.remote, tc.configData, tc.flags)
			if (err == nil) != tc.ok {
				t.Errorf("validateOptions() = %v, want ok %v", err, tc.ok)
			}
		})
	}
}

func TestValidateOptionsSettings(t *testing.T) {
	t.Cleanup(func() { UnrestrictedOptions, AllowedBackends, AllowedEndpoints = false, nil, nil })

	UnrestrictedOptions = true
	if _, err := validateOptions("local", "", map[string]string{"log-file": "/x"}); err != nil {
		t.Errorf("unrestricted: %v", err)
	}
	UnrestrictedOptions = false

	AllowedBackends = []string{"gcs"}
	if valid("google cloud storage", nil) != nil || valid("s3", nil) == nil {
		t.Error("allowed backends not applied")
	}
	AllowedBackends = nil

	AllowedEndpoints = []string{"minio.example.com", ".storage.example.com", "fd00::1"}
	for value, ok := range map[string]bool{
		"http://minio.example.com:9000":  true,
		"https://eu.storage.example.com": true,
		"minio.example.com:22":           true,
		"http://169.254.169.254/":        false,
		"http://storage.example.com":     false,
		"evilstorage.example.com":        false,
		"eu.storage.example.com/bucket":  true,
		"fd00::1":                        true,
		"[fd00::1]:22":                   true,
		// The host of these is evil.test, whatever follows it
		"evil.test/.storage.example.com":             false,
		"evil.test?x=.storage.example.com":           false,
		"evil.test/?x=http://eu.storage.example.com": false,
	} {
		err := valid("s3", map[string]string{"s3-endpoint": value})
		if (err == nil) != ok {
			t.Errorf("endpoint %q: %v, want ok %v", value, err, ok)
		}
	}
	if valid("sftp", map[string]string{"sftp-host": "10.0.0.1"}) == nil {
		t.Error("sftp host not checked")
	}

	for name, tc := range map[string]struct {
		configData string
		ok         bool
	}{
		"google token_uri":     {`service_account_credentials = {"token_uri":"https://oauth2.googleapis.com/token"}`, true},
		"no token_uri":         {`service_account_credentials = {"type":"service_account"}`, true},
		"allowed token_uri":    {`service_account_credentials = {"token_uri":"https://minio.example.com/token"}`, true},
		"other token_uri":      {`service_account_credentials = {"token_uri":"http://evil.test/sa"}`, false},
		"token_uri upper case": {`service_account_credentials = {"TOKEN_URI":"http://evil.test/sa"}`, false},
		"no JSON":              {`service_account_credentials = x`, false},
		"account":              {`account = mystorage1`, true},
		"account with a path":  {`account = evil.test/x?`, false},
	} {
		backend := "google cloud storage"
		if strings.HasPrefix(tc.configData, "account") {
			backend = "azureblob"
		}
		_, err := validateOptions("p", "[p]\ntype = "+backend+"\n"+tc.configData+"\n", nil)
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v, want ok %v", name, err, tc.ok)
		}
	}
	// rclone lets [a.b] inherit the keys of [a]
	if _, err := validateOptions("a.b", "[a]\ntype = b2\naccount = evil.test/x?\n[a.b]\ntype = azureblob\n", nil); err == nil {
		t.Error("inherited account not checked")
	}

	AllowedEndpoints = []string{"a.allowed.test", ".allowed.test", "fd00::1"}
	for _, tc := range []struct {
		backend, option, value string
		ok                     bool
	}{
		{"s3", "endpoint", "a.allowed.test", true},
		{"s3", "endpoint", "a.allowed.test:443", true},
		{"s3", "endpoint", "http://a.allowed.test", true},
		{"s3", "endpoint", "https://a.allowed.test/bucket", true},
		// s3 puts https:// in front of each of these and connects to evil.test, or to a host that is not listed
		{"s3", "endpoint", "evil.test://a.allowed.test", false},
		{"s3", "endpoint", "evil.test://a.allowed.test/", false},
		{"s3", "endpoint", "evil.test://a.allowed.test:443/x", false},
		{"s3", "endpoint", "evil.test:443://a.allowed.test", false},
		{"s3", "endpoint", "//evil.test://a.allowed.test", false},
		{"s3", "endpoint", "evil.test/x://a.allowed.test", false},
		{"s3", "endpoint", "evil.test?x://a.allowed.test", false},
		{"s3", "endpoint", "http:evil.test://a.allowed.test", false},
		{"s3", "endpoint", "https:evil.test://a.allowed.test", false},
		{"s3", "endpoint", "https:/evil.test://a.allowed.test", false},
		{"s3", "endpoint", "httpx://a.allowed.test", false},
		{"s3", "endpoint", "HTTP://a.allowed.test", false},
		{"s3", "endpoint", "evil.test@a.allowed.test:x@evil.test", false},
		{"s3", "endpoint", "a.allowed.test@evil.test", false},
		{"s3", "endpoint", "http://a.allowed.test:80@evil.test/", false},
		{"s3", "endpoint", "http://evil.test\\@a.allowed.test", false},
		{"s3", "endpoint", "a.allowed.test%2fevil.test", false},

		{"swift", "auth", "https://a.allowed.test/v3", true},
		{"swift", "storage_url", "evil.test://a.allowed.test", false},
		{"webdav", "url", "https://a.allowed.test/dav", true},
		{"azureblob", "sas_url", "https://a.allowed.test/c?sig=x", true},
		{"gcs", "endpoint", "evil.test://a.allowed.test", false},
		{"onedrive", "tenant_url", "https://a.allowed.test", true},

		// A zone ends in an allowed suffix, but the address before it is what is connected to
		{"s3", "endpoint", "http://[::1%25.allowed.test]:9000", false},
		{"s3", "endpoint", "[::1%25.allowed.test]", false},
		{"webdav", "url", "http://[::ffff:127.0.0.1%25.allowed.test]/", false},
		{"b2", "endpoint", "http://[2001:db8::1%25x.allowed.test]/", false},
		{"azureblob", "endpoint", "[::1%25.allowed.test]:9000", false},
		{"swift", "auth", "http://[::1%25.allowed.test]:9000/v3", false},
		{"sftp", "host", "[::1%25.allowed.test]", false},
		{"sftp", "host", "::1%.allowed.test", false},
		{"webdav", "url", "http://[fd00::1]:9000", true},

		{"sftp", "host", "a.allowed.test", true},
		{"sftp", "host", "fd00::1", true},
		{"ftp", "host", "[fd00::1]", true},
		// sftp and ftp do not read a host as a URL
		{"sftp", "host", "http://a.allowed.test", false},
		{"sftp", "host", "a.allowed.test/x", false},
		{"sftp", "host", "evil.test:22#.allowed.test", false},
		{"ftp", "host", "evil.test@a.allowed.test", false},
		{"ftp", "host", "[evil.test]:x.allowed.test", false},

		// s3 appends the key to download_url, so without a / a key .evil.test/x would change the host
		{"s3", "download_url", "https://a.allowed.test/", true},
		{"s3", "download_url", "https://a.allowed.test/bucket", true},
		{"s3", "download_url", "https://a.allowed.test", false},
		{"s3", "download_url", "https://a.allowed.test:443", false},
		{"b2", "download_url", "https://a.allowed.test", true},
	} {
		flag := tc.backend + "-" + strings.ReplaceAll(tc.option, "_", "-")
		if err := valid(tc.backend, map[string]string{flag: tc.value}); (err == nil) != tc.ok {
			t.Errorf("%s %q: %v, want ok %v", flag, tc.value, err, tc.ok)
		}
	}
	for configData, ok := range map[string]bool{
		"[a]\ntype = b2\ndownload_url = https://a.allowed.test\n[a.b]\ntype = s3\n":                                         false,
		"[a]\ntype = b2\ndownload_url = https://a.allowed.test/\n[a.b]\ntype = s3\n":                                        true,
		"[a]\ntype = b2\ndownload_url = https://a.allowed.test\n[a.b]\ntype = s3\ndownload_url = https://a.allowed.test/\n": true,
	} {
		if _, err := validateOptions("a.b", configData, nil); (err == nil) != ok {
			t.Errorf("configData %q: %v, want ok %v", configData, err, ok)
		}
	}
	if valid("onedrive", map[string]string{"onedrive-tenant-url": "https://10.0.0.1/_api"}) == nil {
		t.Error("onedrive tenant_url not checked")
	}

	AllowedEndpoints = nil
	if err := valid("azureblob", map[string]string{"azureblob-account": "a/b", "gcs-service-account-credentials": "x"}); err != nil {
		t.Errorf("without allowed endpoints: %v", err)
	}
}

func valid(remote string, flags map[string]string) error {
	_, err := validateOptions(remote, "", flags)
	return err
}

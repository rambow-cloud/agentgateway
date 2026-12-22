package usage

import (
	"os"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

func secret() fstest.MapFS {
	files := fstest.MapFS{}
	for k, v := range map[string]string{"address": "127.0.0.1", "port": "19009", "database": "default", "username": "default", "password": ""} {
		files[k] = &fstest.MapFile{Data: []byte(v)}
	}
	return files
}
func TestConnection(t *testing.T) {
	for key, bad := range map[string]string{"port": "-1", "address": "", "username": "", "tls": "unknown", "ca.crt": "bad"} {
		files := secret()
		files["password"].Data = []byte("credential-redacted")
		files[key] = &fstest.MapFile{Data: []byte(bad)}
		_, err := Open(files, 2, 1)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "credential-redacted")
	}
	files := secret()
	files["tls"] = &fstest.MapFile{Data: []byte("true")}
	files["ca.crt"] = &fstest.MapFile{Data: []byte("bad")}
	_, err := Open(files, 2, 1)
	require.ErrorContains(t, err, "invalid ClickHouse CA")
	delete(files, "ca.crt")
	db, err := Open(files, 2, 1)
	require.NoError(t, err)
	require.Equal(t, 2, db.Stats().MaxOpenConnections)
	require.NoError(t, db.Close())
	_, err = Open(files, 1, 2)
	require.Error(t, err)
	delete(files, "password")
	_, err = Open(files, 1, 0)
	require.Error(t, err)
}

func TestClickHouse(t *testing.T) {
	if os.Getenv("AGW_TEST_CLICKHOUSE") != "1" {
		t.Skip("requires a disposable ClickHouse server on 127.0.0.1:19009")
	}
	db, err := Open(secret(), 2, 1)
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.PingContext(t.Context()))
}

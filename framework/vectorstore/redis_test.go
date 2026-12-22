package vectorstore

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test constants
const (
	RedisTestTimeout        = 30 * time.Second
	TestNamespace           = "TestRedis"
	DefaultTestAddr         = "localhost:6379"
	DefaultRedisTestTimeout = 10 * time.Second
	RedisTestDimension      = 1536
)

// TestSetup provides common test infrastructure
type RedisTestSetup struct {
	Store  *RedisStore
	Logger schemas.Logger
	Config RedisConfig
	ctx    context.Context
	cancel context.CancelFunc
}

// NewRedisTestSetup creates a test setup with environment-driven configuration
func NewRedisTestSetup(t *testing.T) *RedisTestSetup {
	// Get configuration from environment variables

	addr := schemas.NewSecretVar(getEnvWithDefault("REDIS_ADDR", DefaultTestAddr))
	username := schemas.NewSecretVar(os.Getenv("REDIS_USERNAME"))
	password := schemas.NewSecretVar(os.Getenv("REDIS_PASSWORD"))
	db := schemas.NewSecretVar(getEnvWithDefault("REDIS_DB", "0"))
	useTLS := schemas.NewSecretVar(os.Getenv("REDIS_USE_TLS"))
	insecureSkipVerify := schemas.NewSecretVar(os.Getenv("REDIS_INSECURE_SKIP_VERIFY"))
	clusterMode := schemas.NewSecretVar(os.Getenv("REDIS_CLUSTER_MODE"))

	timeoutStr := getEnvWithDefault("REDIS_TIMEOUT", "10s")
	timeout, err := time.ParseDuration(timeoutStr)
	if err != nil {
		timeout = DefaultRedisTestTimeout
	}

	config := RedisConfig{
		Addr:               addr,
		Username:           username,
		Password:           password,
		DB:                 db,
		UseTLS:             useTLS,
		InsecureSkipVerify: insecureSkipVerify,
		ClusterMode:        clusterMode,
		ContextTimeout:     schemas.Duration(timeout),
	}

	logger := bifrost.NewDefaultLogger(schemas.LogLevelInfo)
	ctx, cancel := context.WithTimeout(context.Background(), RedisTestTimeout)

	store, err := newRedisStore(ctx, config, logger)
	if err != nil {
		cancel()
		t.Fatalf("Failed to create Redis store: %v", err)
	}

	setup := &RedisTestSetup{
		Store:  store,
		Logger: logger,
		Config: config,
		ctx:    ctx,
		cancel: cancel,
	}

	// Ensure namespace exists for integration tests
	if !testing.Short() {
		setup.ensureNamespaceExists(t)
	}

	return setup
}

// Cleanup cleans up test resources
func (ts *RedisTestSetup) Cleanup(t *testing.T) {
	defer ts.cancel()

	if !testing.Short() {
		// Clean up test data
		ts.cleanupTestData(t)
	}

	if err := ts.Store.Close(ts.ctx, TestNamespace); err != nil {
		t.Logf("Warning: Failed to close store: %v", err)
	}
}

// ensureNamespaceExists creates the test namespace in Redis
func (ts *RedisTestSetup) ensureNamespaceExists(t *testing.T) {
	// Create namespace with test properties
	properties := map[string]VectorStoreProperties{
		"key": {
			DataType: VectorStorePropertyTypeString,
		},
		"type": {
			DataType: VectorStorePropertyTypeString,
		},
		"test_type": {
			DataType: VectorStorePropertyTypeString,
		},
		"size": {
			DataType: VectorStorePropertyTypeInteger,
		},
		"public": {
			DataType: VectorStorePropertyTypeBoolean,
		},
		"author": {
			DataType: VectorStorePropertyTypeString,
		},
		"request_hash": {
			DataType: VectorStorePropertyTypeString,
		},
		"user": {
			DataType: VectorStorePropertyTypeString,
		},
		"lang": {
			DataType: VectorStorePropertyTypeString,
		},
		"category": {
			DataType: VectorStorePropertyTypeString,
		},
		"content": {
			DataType: VectorStorePropertyTypeString,
		},
		"model": {
			DataType: VectorStorePropertyTypeString,
		},
		"response": {
			DataType: VectorStorePropertyTypeString,
		},
		"expires_at": {
			DataType: VectorStorePropertyTypeInteger,
		},
		"from_bifrost_semantic_cache_plugin": {
			DataType: VectorStorePropertyTypeBoolean,
		},
	}

	err := ts.Store.CreateNamespace(ts.ctx, TestNamespace, RedisTestDimension, properties)
	if err != nil {
		t.Fatalf("Failed to create namespace %q: %v", TestNamespace, err)
	}
	t.Logf("Created test namespace: %s", TestNamespace)
}

// cleanupTestData removes all test objects from the namespace
func (ts *RedisTestSetup) cleanupTestData(t *testing.T) {
	// Delete all objects in the test namespace
	allTestKeys, _, err := ts.Store.GetAll(ts.ctx, TestNamespace, []Query{}, []string{}, nil, 1000)
	if err != nil {
		t.Logf("Warning: Failed to get all test keys: %v", err)
		return
	}

	for _, key := range allTestKeys {
		err := ts.Store.Delete(ts.ctx, TestNamespace, key.ID)
		if err != nil {
			t.Logf("Warning: Failed to delete test key %s: %v", key.ID, err)
		}
	}

	t.Logf("Cleaned up test namespace: %s", TestNamespace)
}

// ============================================================================
// UNIT TESTS
// ============================================================================

func TestRedisConfig_Validation(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelInfo)
	ctx := context.Background()

	tests := []struct {
		name        string
		config      RedisConfig
		expectError bool
		errorMsg    string
	}{
		{
			name: "valid config",
			config: RedisConfig{
				Addr: schemas.NewSecretVar("localhost:6379"),
			},
			expectError: false,
		},
		{
			name: "missing addr",
			config: RedisConfig{
				Username: schemas.NewSecretVar("user"),
			},
			expectError: true,
			errorMsg:    "redis addr is required",
		},
		{
			name: "with credentials",
			config: RedisConfig{
				Addr:     schemas.NewSecretVar("localhost:6379"),
				Username: schemas.NewSecretVar("default"),
				Password: schemas.NewSecretVar(""),
			},
			expectError: false,
		},
		{
			name: "with custom db",
			config: RedisConfig{
				Addr: schemas.NewSecretVar("localhost:6379"),
				DB:   schemas.NewSecretVar("1"),
			},
			expectError: false,
		},
		{
			name: "tls enabled",
			config: RedisConfig{
				Addr:               schemas.NewSecretVar("localhost:6380"),
				UseTLS:             schemas.NewSecretVar("true"),
				InsecureSkipVerify: schemas.NewSecretVar("true"),
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, err := newRedisStore(ctx, tt.config, logger)

			if tt.expectError {
				assert.Error(t, err)
				assert.Nil(t, store)
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg)
				}
			} else {
				// For valid configs, store creation should succeed
				// (connection will fail later when actually using Redis)
				assert.NoError(t, err)
				assert.NotNil(t, store)
			}
		})
	}
}

// readTestCACert loads the CA cert generated by the tests/docker-compose.yml
// redis-certs-init service. Tests requiring CA-verified TLS skip if the file
// isn't present (e.g. when docker compose hasn't been brought up).
func readTestCACert(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../../tests/redis-certs/ca.crt")
	if err != nil {
		t.Skipf("redis test CA cert not available; bring up tests/docker-compose.yml first: %v", err)
	}
	return string(data)
}

func TestNewRedisStore_ConfiguresStandaloneTLSClient(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelInfo)

	store, err := newRedisStore(context.Background(), RedisConfig{
		Addr:               schemas.NewSecretVar("localhost:6380"),
		DB:                 schemas.NewSecretVar("2"),
		UseTLS:             schemas.NewSecretVar("true"),
		InsecureSkipVerify: schemas.NewSecretVar("true"),
	}, logger)
	require.NoError(t, err)

	client, ok := store.client.(*redis.Client)
	require.True(t, ok, "expected standalone redis client")
	require.Equal(t, 2, client.Options().DB)
	require.NotNil(t, client.Options().TLSConfig)
	assert.True(t, client.Options().TLSConfig.InsecureSkipVerify)
}

func TestNewRedisStore_ConfiguresStandaloneTLSClientWithCACert(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelInfo)

	store, err := newRedisStore(context.Background(), RedisConfig{
		Addr:      schemas.NewSecretVar("localhost:6380"),
		DB:        schemas.NewSecretVar("2"),
		UseTLS:    schemas.NewSecretVar("true"),
		CACertPEM: schemas.NewSecretVar(readTestCACert(t)),
	}, logger)
	require.NoError(t, err)

	client, ok := store.client.(*redis.Client)
	require.True(t, ok, "expected standalone redis client")
	require.NotNil(t, client.Options().TLSConfig)
	require.NotNil(t, client.Options().TLSConfig.RootCAs)
	assert.False(t, client.Options().TLSConfig.InsecureSkipVerify)
}

func TestNewRedisStore_ConfiguresClusterTLSClient(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelInfo)

	store, err := newRedisStore(context.Background(), RedisConfig{
		Addr:               schemas.NewSecretVar("localhost:7100"),
		UseTLS:             schemas.NewSecretVar("true"),
		InsecureSkipVerify: schemas.NewSecretVar("true"),
		ClusterMode:        schemas.NewSecretVar("true"),
	}, logger)
	require.NoError(t, err)

	client, ok := store.client.(*redis.ClusterClient)
	require.True(t, ok, "expected redis cluster client")
	require.Equal(t, []string{"localhost:7100"}, client.Options().Addrs)
	require.NotNil(t, client.Options().TLSConfig)
	assert.True(t, client.Options().TLSConfig.InsecureSkipVerify)
}

func TestNewRedisStore_ConfiguresClusterTLSClientWithCACert(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelInfo)

	store, err := newRedisStore(context.Background(), RedisConfig{
		Addr:        schemas.NewSecretVar("localhost:7100"),
		UseTLS:      schemas.NewSecretVar("true"),
		CACertPEM:   schemas.NewSecretVar(readTestCACert(t)),
		ClusterMode: schemas.NewSecretVar("true"),
	}, logger)
	require.NoError(t, err)

	client, ok := store.client.(*redis.ClusterClient)
	require.True(t, ok, "expected redis cluster client")
	require.NotNil(t, client.Options().TLSConfig)
	require.NotNil(t, client.Options().TLSConfig.RootCAs)
	assert.False(t, client.Options().TLSConfig.InsecureSkipVerify)
}

func TestNewRedisStore_RejectsInvalidCACertPEM(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelInfo)

	store, err := newRedisStore(context.Background(), RedisConfig{
		Addr:      schemas.NewSecretVar("localhost:6379"),
		UseTLS:    schemas.NewSecretVar("true"),
		CACertPEM: schemas.NewSecretVar("not-valid-pem"),
	}, logger)
	require.Error(t, err)
	assert.Nil(t, store)
	assert.Contains(t, err.Error(), "failed to configure Redis TLS CA certificate")
}

func TestRedisExpirySeconds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		value   interface{}
		want    int64
		invalid bool
	}{
		{"int", int(123), 123, false},
		{"int64", int64(123), 123, false},
		{"string", "00123", 123, false},
		{"float", float64(123), 123, false},
		{"past", int64(-1), -1, false},
		{"max", int64(math.MaxInt64 / 1000), math.MaxInt64 / 1000, false},
		{"min", int64(math.MinInt64 / 1000), math.MinInt64 / 1000, false},
		{"fraction", 123.5, 0, true},
		{"nan", math.NaN(), 0, true},
		{"infinity", math.Inf(1), 0, true},
		{"float overflow", float64(math.MaxInt64), 0, true},
		{"millisecond overflow", int64(math.MaxInt64/1000 + 1), 0, true},
		{"millisecond underflow", int64(math.MinInt64/1000 - 1), 0, true},
		{"string overflow", "9223372036854775808", 0, true},
		{"malformed", "tomorrow", 0, true},
		{"boolean", true, 0, true},
		{"unsupported", []int{123}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := redisExpirySeconds(tc.value)
			if tc.invalid {
				require.ErrorContains(t, err, "invalid expires_at")
				// A nil client proves validation happens before any Redis write.
				store := &RedisStore{}
				require.ErrorContains(t, store.Add(context.Background(), "ns", "id", nil, map[string]interface{}{"expires_at": tc.value}), "invalid expires_at")
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			}
		})
	}
}

type fakeRedisSearchServer struct {
	listener      net.Listener
	searchErrors  int
	mu            sync.Mutex
	ftSearchCalls int
	sawScan       bool
	commands      [][]string
	denyMulti     bool   // reply to MULTI with NOPERM, as an ACL without MULTI does
	onExec        func() // runs when EXEC arrives, before its reply
}

func newFakeRedisSearchServer(t *testing.T, searchErrors int) *fakeRedisSearchServer {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	server := &fakeRedisSearchServer{
		listener:     listener,
		searchErrors: searchErrors,
	}

	go server.serve(t)
	return server
}

func (s *fakeRedisSearchServer) serve(t *testing.T) {
	t.Helper()

	for {
		conn, err := s.listener.Accept()
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Temporary() {
				continue
			}
			return
		}

		go s.handleConn(t, conn)
	}
}

func (s *fakeRedisSearchServer) handleConn(t *testing.T, conn net.Conn) {
	t.Helper()
	defer conn.Close()

	reader := bufio.NewReader(conn)
	writer := bufio.NewWriter(conn)
	inTransaction, queuedCommands := false, 0

	for {
		command, err := readRESPCommand(reader)
		if err != nil {
			if err == io.EOF || strings.Contains(strings.ToLower(err.Error()), "use of closed network connection") {
				return
			}
			return
		}
		if len(command) == 0 {
			continue
		}
		s.mu.Lock()
		s.commands = append(s.commands, command)
		s.mu.Unlock()

		// Between MULTI and EXEC every command is queued, and EXEC replies
		// with one result per queued command.
		if inTransaction && !strings.EqualFold(command[0], "EXEC") {
			queuedCommands++
			_, _ = writer.WriteString("+QUEUED\r\n")
			if err := flushReplies(reader, writer); err != nil {
				return
			}
			continue
		}

		switch strings.ToUpper(command[0]) {
		case "HELLO":
			_, _ = writer.WriteString("%2\r\n+server\r\n+redis\r\n+version\r\n+7.0.0\r\n")
		case "CLIENT":
			_, _ = writer.WriteString("+OK\r\n")
		case "SELECT":
			_, _ = writer.WriteString("+OK\r\n")
		case "PING":
			_, _ = writer.WriteString("+PONG\r\n")
		case "FT.SEARCH":
			s.mu.Lock()
			s.ftSearchCalls++
			shouldError := s.ftSearchCalls <= s.searchErrors
			s.mu.Unlock()

			if shouldError {
				_, _ = writer.WriteString("-Invalid query\r\n")
			} else {
				_, _ = writer.WriteString("*1\r\n:0\r\n")
			}
		case "SCAN":
			s.mu.Lock()
			s.sawScan = true
			s.mu.Unlock()
			_, _ = writer.WriteString("*2\r\n$1\r\n0\r\n*0\r\n")
		case "HGETALL":
			_, _ = writer.WriteString("*0\r\n")
		case "MULTI":
			s.mu.Lock()
			denyMulti := s.denyMulti
			s.mu.Unlock()
			if denyMulti {
				_, _ = writer.WriteString("-NOPERM User has no permissions to run the 'multi' command\r\n")
				break
			}
			inTransaction, queuedCommands = true, 0
			_, _ = writer.WriteString("+OK\r\n")
		case "EXEC":
			s.mu.Lock()
			onExec := s.onExec
			s.mu.Unlock()
			if onExec != nil {
				onExec()
			}
			if !inTransaction {
				_, _ = writer.WriteString("-ERR EXEC without MULTI\r\n")
				break
			}
			inTransaction = false
			_, _ = fmt.Fprintf(writer, "*%d\r\n%s", queuedCommands, strings.Repeat(":1\r\n", queuedCommands))
		case "HSET", "DEL":
			_, _ = writer.WriteString(":1\r\n")
		default:
			_, _ = writer.WriteString("+OK\r\n")
		}

		if err := flushReplies(reader, writer); err != nil {
			return
		}
	}
}

// flushReplies sends the buffered replies once no received command is left
// unanswered, so a client gets all replies to a pipeline together.
func flushReplies(reader *bufio.Reader, writer *bufio.Writer) error {
	if reader.Buffered() > 0 {
		return nil
	}
	return writer.Flush()
}

// redisReplyError is an error reply from the Redis server, as go-redis reports it.
type redisReplyError string

func (e redisReplyError) Error() string { return string(e) }
func (redisReplyError) RedisError()     {}

func TestRedisTransactionError(t *testing.T) {
	refused := redisReplyError("NOPERM User has no permissions to run the 'hset' command")
	aborted := redisReplyError("EXECABORT Transaction discarded because of previous errors.")
	execDenied := redisReplyError("EXECABORT Transaction discarded because of: NOPERM User has no permissions to run the 'exec' command")
	wrongType := redisReplyError("WRONGTYPE Operation against a key holding the wrong kind of value")
	multiDenied := redisReplyError("NOPERM User has no permissions to run the 'multi' command")
	for _, tc := range []struct {
		name             string
		err              error
		hsetErr          error
		expireErr        error
		wantReport       error
		wantMultiRefused bool
	}{
		// Standalone clients return EXECABORT; cluster clients return the first command error.
		{"standalone expireat refused", aborted, aborted, refused, refused, false},
		{"cluster hset refused", refused, refused, aborted, refused, false},
		{"exec refused", execDenied, execDenied, execDenied, execDenied, false},
		{"wrong type", wrongType, wrongType, nil, wrongType, false},
		// A refused MULTI puts its own error on every command.
		{"multi refused", multiDenied, multiDenied, multiDenied, multiDenied, true},
		// A client-side failure is not a Redis reply, so it does not show that MULTI was refused.
		{"cancelled context", context.Canceled, context.Canceled, context.Canceled, context.Canceled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hset := redis.NewIntCmd(context.Background())
			hset.SetErr(tc.hsetErr)
			expire := redis.NewBoolCmd(context.Background())
			expire.SetErr(tc.expireErr)
			cmds := []redis.Cmder{hset, expire}
			require.Equal(t, tc.wantReport, redisTransactionError(tc.err, cmds))
			require.Equal(t, tc.wantMultiRefused, redisMultiRefused(cmds))
		})
	}
}

// The cleanup DEL after a refused MULTI must not depend on the caller's
// context: cancelling the request once the transaction has been sent must
// not leave behind a hash written without its deadline.
func TestRedisStore_AddCleanupIgnoresRequestCancellation(t *testing.T) {
	server := newFakeRedisSearchServer(t, 0)
	defer server.close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server.mu.Lock()
	server.denyMulti = true
	server.onExec = cancel
	server.mu.Unlock()
	client := redis.NewClient(&redis.Options{Addr: server.addr(), Protocol: 2, DisableIdentity: true})
	defer client.Close()
	store := &RedisStore{client: client}

	err := store.Add(ctx, "custom:ns", "id", nil, map[string]interface{}{"expires_at": int64(123)})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "failed to delete", "cleanup must run despite the cancelled request")
	server.mu.Lock()
	defer server.mu.Unlock()
	require.Contains(t, server.commands, []string{"del", "custom:ns:id"})
}

func TestRedisStore_AddExpiryCommands(t *testing.T) {
	stringDeadline := map[string]VectorStoreProperties{"expires_at": {DataType: VectorStorePropertyTypeString, Filterable: true}}
	for _, tc := range []struct {
		expiry interface{}
		props  map[string]VectorStoreProperties
		stored string
	}{
		{expiry: nil},
		{expiry: "00123", stored: "123"},
		{expiry: "00123", props: stringDeadline, stored: encodeTagValue("123")},
	} {
		expiry := tc.expiry
		t.Run(fmt.Sprintf("expiry=%v/filterable_string=%t", expiry, tc.props != nil), func(t *testing.T) {
			server := newFakeRedisSearchServer(t, 0)
			defer server.close()
			client := redis.NewClient(&redis.Options{Addr: server.addr(), Protocol: 2, DisableIdentity: true})
			defer client.Close()
			store := &RedisStore{client: client}
			store.cacheNamespaceFieldTypes("custom:ns", tc.props)
			metadata := map[string]interface{}{"response": "owned", "expires_at": expiry}
			require.NoError(t, store.Add(context.Background(), "custom:ns", "id", []float32{1}, metadata))
			require.Equal(t, expiry, metadata["expires_at"], "Add must not mutate caller metadata")
			server.mu.Lock()
			defer server.mu.Unlock()
			var writes [][]string
			for _, cmd := range server.commands {
				switch cmd[0] {
				case "multi", "hset", "expireat", "exec", "eval", "evalsha":
					writes = append(writes, cmd)
				}
			}
			if expiry == nil {
				require.Len(t, writes, 1)
				require.Equal(t, "hset", writes[0][0])
				return
			}
			require.Len(t, writes, 4, "expiry must be one MULTI/EXEC transaction and never a script")
			require.Equal(t, []string{"multi"}, writes[0])
			require.Equal(t, []string{"hset", "custom:ns:id"}, writes[1][:2])
			require.Equal(t, []string{"expireat", "custom:ns:id", "123"}, writes[2], "the transaction must touch one cluster key")
			require.Equal(t, []string{"exec"}, writes[3])
			fields := map[string]string{}
			for i := 2; i < len(writes[1]); i += 2 {
				fields[writes[1][i]] = writes[1][i+1]
			}
			require.Equal(t, tc.stored, fields["expires_at"])
			require.Equal(t, "owned", fields["response"])
			require.Equal(t, string(float32SliceToBytes([]float32{1})), fields["embedding"])
		})
	}
}

func (s *fakeRedisSearchServer) close() error {
	return s.listener.Close()
}

func (s *fakeRedisSearchServer) addr() string {
	return s.listener.Addr().String()
}

func (s *fakeRedisSearchServer) stats() (ftSearchCalls int, sawScan bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ftSearchCalls, s.sawScan
}

func readRESPCommand(reader *bufio.Reader) ([]string, error) {
	header, err := reader.ReadString('\n')
	if err != nil {
		return nil, err
	}
	header = strings.TrimSpace(header)
	if header == "" {
		return nil, nil
	}
	if header[0] != '*' {
		return nil, fmt.Errorf("unexpected RESP header %q", header)
	}

	count, err := strconv.Atoi(header[1:])
	if err != nil {
		return nil, fmt.Errorf("invalid RESP array length %q: %w", header, err)
	}

	command := make([]string, 0, count)
	for i := 0; i < count; i++ {
		bulkHeader, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		bulkHeader = strings.TrimSpace(bulkHeader)
		if bulkHeader == "" || bulkHeader[0] != '$' {
			return nil, fmt.Errorf("unexpected RESP bulk header %q", bulkHeader)
		}

		size, err := strconv.Atoi(bulkHeader[1:])
		if err != nil {
			return nil, fmt.Errorf("invalid RESP bulk length %q: %w", bulkHeader, err)
		}

		payload := make([]byte, size+2)
		if _, err := io.ReadFull(reader, payload); err != nil {
			return nil, err
		}
		command = append(command, string(payload[:size]))
	}

	return command, nil
}

func TestRedisStore_ExecuteSearch_DisableScanFallbackOnQuerySyntaxError(t *testing.T) {
	server := newFakeRedisSearchServer(t, 2)
	defer func() {
		require.NoError(t, server.close())
	}()

	client := redis.NewClient(&redis.Options{
		Addr:            server.addr(),
		Protocol:        2,
		DisableIdentity: true,
		MaxRetries:      0,
	})
	defer func() {
		require.NoError(t, client.Close())
	}()

	store := &RedisStore{
		client: client,
		logger: bifrost.NewDefaultLogger(schemas.LogLevelDebug),
		config: RedisConfig{
			ContextTimeout: schemas.Duration(time.Second),
		},
		namespaceFieldTypes: make(map[string]map[string]VectorStoreProperties),
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	_, err := store.executeSearch(WithDisableScanFallback(ctx), TestNamespace, "*", nil, nil, 0, 1)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrQuerySyntax)

	ftSearchCalls, sawScan := server.stats()
	assert.Equal(t, 2, ftSearchCalls)
	assert.False(t, sawScan, "expected executeSearch to return before scan fallback")
}

func TestRedisStore_ParseSearchResults_RESP3Map(t *testing.T) {
	store := &RedisStore{}
	resp := map[interface{}]interface{}{
		"results": []interface{}{
			map[interface{}]interface{}{
				"id": "TestRedis:doc-1",
				"extra_attributes": map[interface{}]interface{}{
					"score":        "0.123",
					"request_hash": "abc123",
					"cache_key":    "session-1",
				},
			},
		},
	}

	results, err := store.parseSearchResults(resp, TestNamespace, []string{"request_hash"})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "doc-1", results[0].ID)
	assert.Equal(t, "abc123", results[0].Properties["request_hash"])
	assert.Equal(t, "0.123", results[0].Properties["score"])
	assert.NotContains(t, results[0].Properties, "cache_key")
	require.NotNil(t, results[0].Score)
	assert.InDelta(t, 0.123, *results[0].Score, 0.000001)
}

func TestRedisStore_ParseSearchResults_RESP2Array(t *testing.T) {
	store := &RedisStore{}
	resp := []interface{}{
		int64(1),
		"TestRedis:doc-2",
		[]interface{}{
			"score", []byte("0.25"),
			"request_hash", "def456",
			"cache_key", "session-2",
		},
	}

	results, err := store.parseSearchResults(resp, TestNamespace, nil)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "doc-2", results[0].ID)
	assert.Equal(t, "def456", results[0].Properties["request_hash"])
	assert.Equal(t, "session-2", results[0].Properties["cache_key"])
	assert.Equal(t, []byte("0.25"), results[0].Properties["score"])
	require.NotNil(t, results[0].Score)
	assert.InDelta(t, 0.25, *results[0].Score, 0.000001)
}

func TestRedisStore_ParseSearchResults_RESP3StringKeyMap(t *testing.T) {
	store := &RedisStore{}
	resp := map[string]interface{}{
		"results": []interface{}{
			map[string]interface{}{
				"id": "TestRedis:doc-3",
				"extra_attributes": map[string]interface{}{
					"score":        "0.456",
					"request_hash": "ghi789",
					"cache_key":    "session-3",
				},
			},
		},
	}

	results, err := store.parseSearchResults(resp, TestNamespace, []string{"request_hash"})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "doc-3", results[0].ID)
	assert.Equal(t, "ghi789", results[0].Properties["request_hash"])
	assert.Equal(t, "0.456", results[0].Properties["score"])
	assert.NotContains(t, results[0].Properties, "cache_key")
	require.NotNil(t, results[0].Score)
	assert.InDelta(t, 0.456, *results[0].Score, 0.000001)
}

func TestRedisStore_ParseSearchResults_EmptyRESP2(t *testing.T) {
	store := &RedisStore{}
	// RESP2 array with total count 0 and no documents
	resp := []interface{}{
		int64(0),
	}

	results, err := store.parseSearchResults(resp, TestNamespace, nil)
	require.NoError(t, err)
	assert.Empty(t, results)
}

// TestVectorDimensionFromFTInfo covers both protocol shapes of the FT.INFO
// reply. The typed FTInfo helper this replaced could not decode under RESP3, so
// the dimension check it fed silently never ran on a client speaking RESP3.
func TestVectorDimensionFromFTInfo(t *testing.T) {
	// What a live RESP3 server returns: each attribute entry is a map.
	vectorAttributeMap := map[interface{}]interface{}{
		"identifier":      "embedding",
		"attribute":       "embedding",
		"type":            "VECTOR",
		"algorithm":       "HNSW",
		"data_type":       "FLOAT32",
		"dim":             1536,
		"distance_metric": "COSINE",
		"flags":           []interface{}{},
	}
	// RESP2 renders the same entry as a flat key/value sequence.
	vectorAttributeFlat := []interface{}{
		"identifier", "embedding",
		"attribute", "embedding",
		"type", "VECTOR",
		"algorithm", "HNSW",
		"data_type", "FLOAT32",
		"dim", int64(1536),
		"distance_metric", "COSINE",
	}
	tagAttribute := []interface{}{
		"identifier", "tier",
		"attribute", "tier",
		"type", "TAG",
		"SEPARATOR", ",",
	}

	tests := []struct {
		name     string
		reply    interface{}
		expected int
		found    bool
	}{
		{
			name: "RESP3 map with map attribute entries",
			reply: map[interface{}]interface{}{
				"index_name": "BifrostComplexityRouter",
				"attributes": []interface{}{vectorAttributeMap},
			},
			expected: 1536,
			found:    true,
		},
		{
			name: "RESP3 map with flat attribute entries",
			reply: map[interface{}]interface{}{
				"index_name": "BifrostComplexityRouter",
				"attributes": []interface{}{tagAttribute, vectorAttributeFlat},
			},
			expected: 1536,
			found:    true,
		},
		{
			name: "RESP3 string-keyed map",
			reply: map[string]interface{}{
				"attributes": []interface{}{vectorAttributeMap},
			},
			expected: 1536,
			found:    true,
		},
		{
			name: "RESP2 flat sequence",
			reply: []interface{}{
				"index_name", "BifrostComplexityRouter",
				"attributes", []interface{}{vectorAttributeFlat},
			},
			expected: 1536,
			found:    true,
		},
		{
			// Redis reports numerics as strings under RESP2 and as integers
			// under RESP3, so both must parse.
			name:     "dim as string",
			reply:    map[string]interface{}{"attributes": []interface{}{[]interface{}{"type", "VECTOR", "dim", "768"}}},
			expected: 768,
			found:    true,
		},
		{
			name:  "no vector attribute",
			reply: map[string]interface{}{"attributes": []interface{}{tagAttribute}},
			found: false,
		},
		{
			name:  "no attributes field",
			reply: map[string]interface{}{"index_name": "x"},
			found: false,
		},
		{
			name:  "unexpected shape",
			reply: "not-a-reply",
			found: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dimension, ok := vectorDimensionFromFTInfo(tt.reply)
			assert.Equal(t, tt.found, ok)
			if tt.found {
				assert.Equal(t, tt.expected, dimension)
			}
		})
	}
}

// TestRedisStore_CreateNamespaceRejectsDimensionChange proves the guard fires
// against a live server: recreating an existing index with a different
// dimension must fail rather than silently reuse the old index.
func TestRedisStore_CreateNamespaceRejectsDimensionChange(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewRedisTestSetup(t)
	defer setup.Cleanup(t)

	namespace := TestNamespace + "_dimguard"
	_ = setup.Store.DeleteNamespace(setup.ctx, namespace)
	defer func() { _ = setup.Store.DeleteNamespace(setup.ctx, namespace) }()

	require.NoError(t, setup.Store.CreateNamespace(setup.ctx, namespace, RedisTestDimension, nil))

	// Recreating at the same dimension stays idempotent.
	require.NoError(t, setup.Store.CreateNamespace(setup.ctx, namespace, RedisTestDimension, nil))

	err := setup.Store.CreateNamespace(setup.ctx, namespace, RedisTestDimension/2, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists with dimension")
	assert.ErrorIs(t, err, ErrDimensionMismatch, "callers tell a config mistake apart from a store failure by this sentinel")
}

// TestRedisStore_GetNearestScoresCosineSimilarity pins GetNearest's threshold and score to cosine
// similarity, the scale every store uses.
func TestRedisStore_GetNearestScoresCosineSimilarity(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewRedisTestSetup(t)
	defer setup.Cleanup(t)

	namespace := TestNamespace + "_cosine"
	properties := map[string]VectorStoreProperties{"label": {DataType: VectorStorePropertyTypeString}}
	_ = setup.Store.DeleteNamespace(setup.ctx, namespace)
	defer func() { _ = setup.Store.DeleteNamespace(setup.ctx, namespace) }()
	require.NoError(t, setup.Store.CreateNamespace(setup.ctx, namespace, 2, properties))

	require.NoError(t, setup.Store.Add(setup.ctx, namespace, generateUUID(), unitVectorAtCosine(2, 0.9), map[string]interface{}{"label": "close"}))
	require.NoError(t, setup.Store.Add(setup.ctx, namespace, generateUUID(), unitVectorAtCosine(2, 0.7), map[string]interface{}{"label": "far"}))

	results, err := setup.Store.GetNearest(setup.ctx, namespace, unitVectorAtCosine(2, 1), nil, []string{"label"}, 0.8, 10)
	require.NoError(t, err)
	require.Len(t, results, 1, "only the vector at cosine 0.9 clears a 0.8 threshold")
	assert.Equal(t, "close", results[0].Properties["label"])
	require.NotNil(t, results[0].Score)
	assert.InDelta(t, 0.9, *results[0].Score, 1e-3)
}

func TestRedisStore_ParseSearchResults_ByteScore(t *testing.T) {
	store := &RedisStore{}
	// Simulates Valkey RESP2 returning score as []byte
	resp := []interface{}{
		int64(1),
		"TestRedis:doc-4",
		[]interface{}{
			"score", []byte("0.75"),
			"request_hash", "jkl012",
		},
	}

	results, err := store.parseSearchResults(resp, TestNamespace, nil)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "doc-4", results[0].ID)
	require.NotNil(t, results[0].Score)
	assert.InDelta(t, 0.75, *results[0].Score, 0.000001)
}

func TestRedisStore_ParseSearchResults_NamespaceWithColon(t *testing.T) {
	store := &RedisStore{}
	namespace := "ns:team"
	resp := map[interface{}]interface{}{
		"results": []interface{}{
			map[interface{}]interface{}{
				"id": namespace + ":doc-1",
				"extra_attributes": map[interface{}]interface{}{
					"request_hash": "abc123",
				},
			},
		},
	}

	results, err := store.parseSearchResults(resp, namespace, nil)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "doc-1", results[0].ID)
}

func TestParseSearchResultIDs(t *testing.T) {
	t.Run("RESP3 map parses namespace-trimmed ids", func(t *testing.T) {
		namespace := "ns:team"
		resp := map[interface{}]interface{}{
			"results": []interface{}{
				map[interface{}]interface{}{"id": namespace + ":doc-1"},
				map[interface{}]interface{}{"id": "other:doc-2"},
			},
		}

		ids := parseSearchResultIDs(resp, namespace)
		assert.Equal(t, []string{"doc-1", "other:doc-2"}, ids)
	})

	t.Run("RESP2 no-content parses ids", func(t *testing.T) {
		namespace := "ns"
		resp := []interface{}{
			int64(2),
			"ns:doc-1",
			"ns:doc-2",
		}

		ids := parseSearchResultIDs(resp, namespace)
		assert.Equal(t, []string{"doc-1", "doc-2"}, ids)
	})

	t.Run("RESP2 pair payload parses ids", func(t *testing.T) {
		namespace := "ns"
		resp := []interface{}{
			int64(2),
			"ns:doc-1", []interface{}{"field", "value"},
			"ns:doc-2", []interface{}{"field", "value"},
		}

		ids := parseSearchResultIDs(resp, namespace)
		assert.Equal(t, []string{"doc-1", "doc-2"}, ids)
	})
}

func TestParseOffsetCursor(t *testing.T) {
	tests := []struct {
		name      string
		cursor    *string
		want      int
		errSubstr string
	}{
		{
			name:   "nil cursor",
			cursor: nil,
			want:   0,
		},
		{
			name:   "empty cursor",
			cursor: ptr(""),
			want:   0,
		},
		{
			name:   "valid positive cursor",
			cursor: ptr("12"),
			want:   12,
		},
		{
			name:      "negative cursor errors",
			cursor:    ptr("-1"),
			errSubstr: "cannot be negative",
		},
		{
			name:      "cursor overflow errors",
			cursor:    ptr("2147483648"),
			errSubstr: "exceeds maximum allowed value",
		},
		{
			name:   "invalid cursor treated as zero",
			cursor: ptr("not-a-number"),
			want:   0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseOffsetCursor(tt.cursor)
			if tt.errSubstr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errSubstr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestBuildRedisQueryCondition_NumericEquality(t *testing.T) {
	fieldTypes := map[string]VectorStoreProperties{
		"size": {DataType: VectorStorePropertyTypeInteger},
		"type": {DataType: VectorStorePropertyTypeString},
	}

	tests := []struct {
		name     string
		query    Query
		expected string
	}{
		{
			name: "numeric equal uses range syntax for integer field",
			query: Query{
				Field:    "size",
				Operator: QueryOperatorEqual,
				Value:    1024,
			},
			expected: "@size:[1024 1024]",
		},
		{
			name: "numeric not equal uses negative range syntax for integer field",
			query: Query{
				Field:    "size",
				Operator: QueryOperatorNotEqual,
				Value:    1024,
			},
			expected: "-@size:[1024 1024]",
		},
		{
			name: "string field equal remains tag syntax",
			query: Query{
				Field:    "type",
				Operator: QueryOperatorEqual,
				Value:    "pdf",
			},
			expected: "@type:{pdf}",
		},
		{
			name: "unknown field with numeric literal falls back to numeric range",
			query: Query{
				Field:    "unknown_field",
				Operator: QueryOperatorEqual,
				Value:    7,
			},
			expected: "@unknown_field:[7 7]",
		},
		{
			name: "known non-numeric field with numeric literal remains tag",
			query: Query{
				Field:    "type",
				Operator: QueryOperatorEqual,
				Value:    7,
			},
			expected: "@type:{7}",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildRedisQueryCondition(tt.query, fieldTypes)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestEscapeSearchValue(t *testing.T) {
	tests := []struct {
		name     string
		value    string
		expected string
	}{
		{
			name:     "plain alphanumeric unchanged",
			value:    "gpt4o_mini",
			expected: "gpt4o_mini",
		},
		{
			name:     "colon in ollama-style model tag",
			value:    "gemma31b-q6:latest",
			expected: `gemma31b\-q6\:latest`,
		},
		{
			name:     "slash in provider-prefixed model",
			value:    "openai/gpt-4o",
			expected: `openai\/gpt\-4o`,
		},
		{
			name:     "equals plus and semicolon",
			value:    "a=b+c;d",
			expected: `a\=b\+c\;d`,
		},
		{
			name:     "angle brackets",
			value:    "a<b>c",
			expected: `a\<b\>c`,
		},
		{
			name:     "literal backslash",
			value:    `a\b`,
			expected: `a\\b`,
		},
		{
			name:     "space and punctuation",
			value:    "my model.v1,x",
			expected: `my\ model\.v1\,x`,
		},
		{
			name:     "previously covered specials still escaped",
			value:    `(){}[]*?|&!@#$%^~` + "`" + `"'`,
			expected: `\(\)\{\}\[\]\*\?\|\&\!\@\#\$\%\^\~\` + "`" + `\"\'`,
		},
		{
			name:     "non-ascii unchanged",
			value:    "модель-テスト",
			expected: `модель\-テスト`,
		},
		{
			name:     "malformed utf-8 bytes preserved",
			value:    "a\xffb",
			expected: "a\xffb",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, escapeSearchValue(tt.value))
		})
	}
}

func TestBuildRedisQueryCondition_TagValueEscaping(t *testing.T) {
	fieldTypes := map[string]VectorStoreProperties{
		"model": {DataType: VectorStorePropertyTypeString},
	}

	tests := []struct {
		name     string
		query    Query
		expected string
	}{
		{
			name: "equal with colon in model tag",
			query: Query{
				Field:    "model",
				Operator: QueryOperatorEqual,
				Value:    "gemma31b-q6:latest",
			},
			expected: `@model:{gemma31b\-q6\:latest}`,
		},
		{
			name: "not equal with slash-prefixed model",
			query: Query{
				Field:    "model",
				Operator: QueryOperatorNotEqual,
				Value:    "openai/gpt-4o",
			},
			expected: `-@model:{openai\/gpt\-4o}`,
		},
		{
			name: "contains any escapes each value",
			query: Query{
				Field:    "model",
				Operator: QueryOperatorContainsAny,
				Value:    []interface{}{"a:b", "c/d"},
			},
			expected: `(@model:{a\:b} | @model:{c\/d})`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, buildRedisQueryCondition(tt.query, fieldTypes))
		})
	}
}

func ptr(v string) *string {
	return bifrost.Ptr(v)
}

func TestMatchesQueriesForScan(t *testing.T) {
	tests := []struct {
		name       string
		properties map[string]interface{}
		queries    []Query
		expected   bool
	}{
		// GreaterThan
		{
			name:       "GreaterThan true",
			properties: map[string]interface{}{"size": "1024"},
			queries:    []Query{{Field: "size", Operator: QueryOperatorGreaterThan, Value: 1000}},
			expected:   true,
		},
		{
			name:       "GreaterThan false",
			properties: map[string]interface{}{"size": "500"},
			queries:    []Query{{Field: "size", Operator: QueryOperatorGreaterThan, Value: 1000}},
			expected:   false,
		},
		{
			name:       "GreaterThan equal value is false",
			properties: map[string]interface{}{"size": "1000"},
			queries:    []Query{{Field: "size", Operator: QueryOperatorGreaterThan, Value: 1000}},
			expected:   false,
		},
		// LessThan
		{
			name:       "LessThan true",
			properties: map[string]interface{}{"size": "500"},
			queries:    []Query{{Field: "size", Operator: QueryOperatorLessThan, Value: 1000}},
			expected:   true,
		},
		{
			name:       "LessThan false",
			properties: map[string]interface{}{"size": "1024"},
			queries:    []Query{{Field: "size", Operator: QueryOperatorLessThan, Value: 1000}},
			expected:   false,
		},
		{
			name:       "LessThan equal value is false",
			properties: map[string]interface{}{"size": "1000"},
			queries:    []Query{{Field: "size", Operator: QueryOperatorLessThan, Value: 1000}},
			expected:   false,
		},
		// GreaterThanOrEqual
		{
			name:       "GreaterThanOrEqual boundary true",
			properties: map[string]interface{}{"size": "1000"},
			queries:    []Query{{Field: "size", Operator: QueryOperatorGreaterThanOrEqual, Value: 1000}},
			expected:   true,
		},
		{
			name:       "GreaterThanOrEqual above true",
			properties: map[string]interface{}{"size": "1001"},
			queries:    []Query{{Field: "size", Operator: QueryOperatorGreaterThanOrEqual, Value: 1000}},
			expected:   true,
		},
		{
			name:       "GreaterThanOrEqual below false",
			properties: map[string]interface{}{"size": "999"},
			queries:    []Query{{Field: "size", Operator: QueryOperatorGreaterThanOrEqual, Value: 1000}},
			expected:   false,
		},
		// LessThanOrEqual
		{
			name:       "LessThanOrEqual boundary true",
			properties: map[string]interface{}{"size": "1000"},
			queries:    []Query{{Field: "size", Operator: QueryOperatorLessThanOrEqual, Value: 1000}},
			expected:   true,
		},
		{
			name:       "LessThanOrEqual below true",
			properties: map[string]interface{}{"size": "999"},
			queries:    []Query{{Field: "size", Operator: QueryOperatorLessThanOrEqual, Value: 1000}},
			expected:   true,
		},
		{
			name:       "LessThanOrEqual above false",
			properties: map[string]interface{}{"size": "1001"},
			queries:    []Query{{Field: "size", Operator: QueryOperatorLessThanOrEqual, Value: 1000}},
			expected:   false,
		},
		// Non-numeric value
		{
			name:       "Non-numeric string returns false for GreaterThan",
			properties: map[string]interface{}{"size": "not-a-number"},
			queries:    []Query{{Field: "size", Operator: QueryOperatorGreaterThan, Value: 1000}},
			expected:   false,
		},
		{
			name:       "Non-numeric string returns false for LessThan",
			properties: map[string]interface{}{"size": "abc"},
			queries:    []Query{{Field: "size", Operator: QueryOperatorLessThan, Value: 1000}},
			expected:   false,
		},
		// Missing field
		{
			name:       "Missing field returns false for GreaterThan",
			properties: map[string]interface{}{},
			queries:    []Query{{Field: "size", Operator: QueryOperatorGreaterThan, Value: 1000}},
			expected:   false,
		},
		{
			name:       "Missing field returns false for LessThanOrEqual",
			properties: map[string]interface{}{},
			queries:    []Query{{Field: "size", Operator: QueryOperatorLessThanOrEqual, Value: 1000}},
			expected:   false,
		},
		// Float values
		{
			name:       "Float GreaterThan",
			properties: map[string]interface{}{"score": "0.95"},
			queries:    []Query{{Field: "score", Operator: QueryOperatorGreaterThan, Value: 0.5}},
			expected:   true,
		},
		{
			name:       "Float LessThan",
			properties: map[string]interface{}{"score": "0.3"},
			queries:    []Query{{Field: "score", Operator: QueryOperatorLessThan, Value: 0.5}},
			expected:   true,
		},
		// Multiple queries combined
		{
			name:       "Multiple numeric queries all match",
			properties: map[string]interface{}{"size": "500", "count": "10"},
			queries: []Query{
				{Field: "size", Operator: QueryOperatorGreaterThan, Value: 100},
				{Field: "count", Operator: QueryOperatorLessThanOrEqual, Value: 10},
			},
			expected: true,
		},
		{
			name:       "Multiple numeric queries one fails",
			properties: map[string]interface{}{"size": "500", "count": "20"},
			queries: []Query{
				{Field: "size", Operator: QueryOperatorGreaterThan, Value: 100},
				{Field: "count", Operator: QueryOperatorLessThanOrEqual, Value: 10},
			},
			expected: false,
		},
		// Empty queries
		{
			name:       "No queries matches everything",
			properties: map[string]interface{}{"size": "500"},
			queries:    []Query{},
			expected:   true,
		},
		// ContainsAny / ContainsAll
		{
			name:       "ContainsAny true with JSON array property",
			properties: map[string]interface{}{"tags": "[\"red\",\"blue\"]"},
			queries:    []Query{{Field: "tags", Operator: QueryOperatorContainsAny, Value: []interface{}{"green", "blue"}}},
			expected:   true,
		},
		{
			name:       "ContainsAny false with JSON array property",
			properties: map[string]interface{}{"tags": "[\"red\",\"blue\"]"},
			queries:    []Query{{Field: "tags", Operator: QueryOperatorContainsAny, Value: []interface{}{"green", "yellow"}}},
			expected:   false,
		},
		{
			name:       "ContainsAll true with JSON array property",
			properties: map[string]interface{}{"tags": "[\"red\",\"blue\",\"green\"]"},
			queries:    []Query{{Field: "tags", Operator: QueryOperatorContainsAll, Value: []interface{}{"red", "green"}}},
			expected:   true,
		},
		{
			name:       "ContainsAll false with JSON array property",
			properties: map[string]interface{}{"tags": "[\"red\",\"blue\"]"},
			queries:    []Query{{Field: "tags", Operator: QueryOperatorContainsAll, Value: []interface{}{"red", "green"}}},
			expected:   false,
		},
		{
			name:       "ContainsAny true with scalar string property",
			properties: map[string]interface{}{"tags": "red"},
			queries:    []Query{{Field: "tags", Operator: QueryOperatorContainsAny, Value: []interface{}{"red", "green"}}},
			expected:   true,
		},
		{
			name:       "ContainsAll false with scalar string property",
			properties: map[string]interface{}{"tags": "red"},
			queries:    []Query{{Field: "tags", Operator: QueryOperatorContainsAll, Value: []interface{}{"red", "green"}}},
			expected:   false,
		},
		{
			name:       "ContainsAny malformed query value returns false",
			properties: map[string]interface{}{"tags": "[\"red\",\"blue\"]"},
			queries:    []Query{{Field: "tags", Operator: QueryOperatorContainsAny, Value: "red"}},
			expected:   false,
		},
		{
			name:       "ContainsAll missing field returns false",
			properties: map[string]interface{}{},
			queries:    []Query{{Field: "tags", Operator: QueryOperatorContainsAll, Value: []interface{}{"red"}}},
			expected:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := matchesQueriesForScan(tt.properties, tt.queries)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// ============================================================================
// INTEGRATION TESTS (require real Redis instance with RediSearch)
// ============================================================================

// redisKeyDeleted reports whether key is gone. A failed EXISTS never counts as
// deleted, so a lost connection cannot satisfy an expiry assertion.
func redisKeyDeleted(ctx context.Context, client redis.Cmdable, key string) bool {
	count, err := client.Exists(ctx, key).Result()
	return err == nil && count == 0
}

// Expiration must reclaim hashes and their vectors even when no later cache
// request matches them. A hit-before/miss-after test alone cannot detect a leak.
func TestRedisStore_ExpiresEntriesWithoutReads(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}
	setup := NewRedisTestSetup(t)
	defer setup.Cleanup(t)
	id := generateUUID()
	key := buildKey(TestNamespace, id)
	embedding := make([]float32, RedisTestDimension)
	embedding[0] = 1
	expiresAt := time.Now().Add(3 * time.Second).Unix()
	require.NoError(t, setup.Store.Add(setup.ctx, TestNamespace, id, embedding, map[string]interface{}{
		"type": id, "expires_at": expiresAt, "response": "cached response",
	}))
	ttl, err := setup.Store.client.PTTL(setup.ctx, key).Result()
	require.NoError(t, err)
	require.Positive(t, ttl, "expires_at must also set native key expiry")
	freshID := generateUUID()
	freshVector := make([]float32, RedisTestDimension)
	freshVector[0], freshVector[1] = 0.9, float32(math.Sqrt(1-0.9*0.9))
	require.NoError(t, setup.Store.Add(setup.ctx, TestNamespace, freshID, freshVector, map[string]interface{}{
		"type": id, "expires_at": time.Now().Add(time.Minute).Unix(), "response": "fresh response",
	}))
	queries := []Query{{Field: "type", Operator: QueryOperatorEqual, Value: id}}
	require.Eventually(t, func() bool {
		results, err := setup.Store.GetNearest(setup.ctx, TestNamespace, embedding, queries, []string{"response"}, 0.8, 1)
		return err == nil && len(results) == 1 && results[0].ID == id
	}, time.Second, 10*time.Millisecond)
	time.Sleep(time.Until(time.Unix(expiresAt, 0)))
	require.Eventually(t, func() bool {
		return redisKeyDeleted(setup.ctx, setup.Store.client, key)
	}, time.Second, 10*time.Millisecond)
	_, err = setup.Store.GetChunk(setup.ctx, TestNamespace, id)
	require.ErrorContains(t, err, "not found")
	results, err := setup.Store.GetNearest(setup.ctx, TestNamespace, embedding, queries, []string{"response"}, 0.8, 1)
	require.NoError(t, err)
	require.Len(t, results, 1, "expired nearest neighbor must not mask a still-valid candidate")
	require.Equal(t, freshID, results[0].ID)
}

func TestRedisStore_ExpiryWriteSafety(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}
	setup := NewRedisTestSetup(t)
	defer setup.Cleanup(t)
	store, ctx := setup.Store, setup.ctx
	id := generateUUID()
	key := buildKey(TestNamespace, id)
	expiresAt := time.Now().Add(time.Minute).Unix()
	for _, expiry := range []interface{}{int(expiresAt), expiresAt, float64(expiresAt), fmt.Sprintf("0%d", expiresAt)} {
		metadata := map[string]interface{}{"response": "first", "expires_at": expiry}
		require.NoError(t, store.Add(ctx, TestNamespace, id, nil, metadata))
		require.Equal(t, expiry, metadata["expires_at"])
		require.Equal(t, strconv.FormatInt(expiresAt, 10), store.client.HGet(ctx, key, "expires_at").Val())
		actual, err := store.client.Do(ctx, "EXPIRETIME", key).Int64()
		require.NoError(t, err)
		require.Equal(t, expiresAt, actual)
	}
	// An actual rewrite refreshes the absolute deadline. Reads do not.
	expiresAt += 60
	require.NoError(t, store.Add(ctx, TestNamespace, id, nil, map[string]interface{}{"response": "second", "expires_at": expiresAt}))
	_, err := store.GetChunk(ctx, TestNamespace, id)
	require.NoError(t, err)
	actual, err := store.client.Do(ctx, "EXPIRETIME", key).Int64()
	require.NoError(t, err)
	require.Equal(t, expiresAt, actual)
	before := store.client.HGetAll(ctx, key).Val()
	for _, invalid := range []interface{}{true, "bad", 1.5, int64(math.MaxInt64)} {
		require.ErrorContains(t, store.Add(ctx, TestNamespace, id, nil, map[string]interface{}{"response": "bad", "expires_at": invalid}), "invalid expires_at")
		require.Equal(t, before, store.client.HGetAll(ctx, key).Val())
	}
	// Metadata must be fully serialized before the transaction mutates Redis.
	require.Error(t, store.Add(ctx, TestNamespace, id, nil, map[string]interface{}{"expires_at": expiresAt, "bad": make(chan int)}))
	require.Equal(t, before, store.client.HGetAll(ctx, key).Val())
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.Error(t, store.Add(cancelled, TestNamespace, id, nil, map[string]interface{}{"expires_at": expiresAt, "response": "cancelled"}))
	require.Equal(t, before, store.client.HGetAll(ctx, key).Val())
	// Missing/null expiry leaves HSET's existing TTL semantics unchanged.
	for _, metadata := range []map[string]interface{}{{"response": "plain"}, {"response": "plain", "expires_at": nil}} {
		plainID := generateUUID()
		plainKey := buildKey(TestNamespace, plainID)
		require.NoError(t, store.Add(ctx, TestNamespace, plainID, nil, metadata))
		require.Equal(t, time.Duration(-1), store.client.PTTL(ctx, plainKey).Val())
		require.NoError(t, store.client.ExpireAt(ctx, plainKey, time.Unix(expiresAt, 0)).Err())
		require.NoError(t, store.Add(ctx, TestNamespace, plainID, nil, metadata))
		actual, err := store.client.Do(ctx, "EXPIRETIME", plainKey).Int64()
		require.NoError(t, err)
		require.Equal(t, expiresAt, actual)
	}
	wrongID := generateUUID()
	wrongKey := buildKey(TestNamespace, wrongID)
	require.NoError(t, store.client.Set(ctx, wrongKey, "not a hash", 0).Err())
	defer store.client.Del(ctx, wrongKey)
	require.ErrorContains(t, store.Add(ctx, TestNamespace, wrongID, nil, map[string]interface{}{"expires_at": expiresAt}), "WRONGTYPE")
	require.Equal(t, "not a hash", store.client.Get(ctx, wrongKey).Val())
	// Documented trade-off: MULTI/EXEC has no rollback, so EXPIREAT still
	// applies to a foreign non-hash key that occupies a cache key.
	require.Positive(t, store.client.PTTL(ctx, wrongKey).Val())
	// A stream completing after its first-chunk deadline must not persist.
	require.NoError(t, store.Add(ctx, TestNamespace, id, nil, map[string]interface{}{"expires_at": int64(1)}))
	require.True(t, redisKeyDeleted(ctx, store.client, key), "a past deadline must delete the key")
	// Concurrent rewrites must leave matching hash metadata and native expiry.
	var wg sync.WaitGroup
	writeErrs := make(chan error, 32)
	for i := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			writeErrs <- store.Add(ctx, TestNamespace, id, nil, map[string]interface{}{"expires_at": expiresAt + int64(i)})
		}()
	}
	wg.Wait()
	close(writeErrs)
	for err := range writeErrs {
		require.NoError(t, err)
	}
	stored, err := store.client.HGet(ctx, key, "expires_at").Int64()
	require.NoError(t, err)
	actual, err = store.client.Do(ctx, "EXPIRETIME", key).Int64()
	require.NoError(t, err)
	require.Equal(t, stored, actual)
}

func TestRedisStore_ExpiryPermissionDenied(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}
	setup := NewRedisTestSetup(t)
	defer setup.Cleanup(t)
	if _, ok := setup.Store.client.(*redis.Client); !ok {
		t.Skip("ACL fixture requires standalone Redis; expiry writes are tested separately on clusters")
	}
	for _, tc := range []struct {
		denied []string
		want   string // "stored", "rejected" (existing entry untouched) or "removed" (key deleted)
	}{
		// Redis rejects these while queueing, so EXEC discards the whole write.
		{denied: []string{"expireat"}, want: "rejected"},
		{denied: []string{"hset"}, want: "rejected"},
		{denied: []string{"exec"}, want: "rejected"},
		// Without MULTI, Redis runs HSET (and EXPIREAT, if allowed) as plain
		// commands, so Add deletes the key instead of risking a hash that never
		// expires.
		{denied: []string{"multi"}, want: "removed"},
		{denied: []string{"multi", "expireat"}, want: "removed"},
		// Expiring writes must not depend on scripting permissions.
		{denied: []string{"@scripting"}, want: "stored"},
	} {
		t.Run(strings.Join(tc.denied, "+"), func(t *testing.T) {
			user := "expiry-" + generateUUID()
			key := buildKey(TestNamespace, user)
			acl := []interface{}{"ACL", "SETUSER", user, "on", ">expiry-test-password", "~" + key, "+@all"}
			for _, command := range tc.denied {
				acl = append(acl, "-"+command)
			}
			require.NoError(t, setup.Store.client.Do(setup.ctx, acl...).Err())
			defer setup.Store.client.Do(setup.ctx, "ACL", "DELUSER", user)
			defer setup.Store.client.Del(setup.ctx, key)
			config := setup.Config
			config.Username = schemas.NewSecretVar(user)
			config.Password = schemas.NewSecretVar("expiry-test-password")
			limited, err := newRedisStore(setup.ctx, config, setup.Logger)
			require.NoError(t, err)
			defer limited.Close(setup.ctx, TestNamespace)
			metadata := map[string]interface{}{"expires_at": time.Now().Add(time.Minute).Unix(), "response": "limited"}

			err = limited.Add(setup.ctx, TestNamespace, user, nil, metadata)
			if tc.want == "stored" {
				require.NoError(t, err)
				require.Positive(t, setup.Store.client.PTTL(setup.ctx, key).Val(), "a stored entry must carry its deadline")
				return
			}
			require.ErrorContains(t, err, "NOPERM")
			require.True(t, redisKeyDeleted(setup.ctx, setup.Store.client, key), "a refused write must not leave a hash that never expires")
			// An existing entry is untouched when EXEC discards the write, and
			// removed when the commands ran outside a transaction.
			require.NoError(t, setup.Store.client.HSet(setup.ctx, key, "response", "original").Err())
			require.Error(t, limited.Add(setup.ctx, TestNamespace, user, nil, metadata))
			if tc.want == "rejected" {
				require.Equal(t, "original", setup.Store.client.HGet(setup.ctx, key, "response").Val())
			} else {
				require.True(t, redisKeyDeleted(setup.ctx, setup.Store.client, key))
			}
		})
	}
}

// Optional addresses cover legacy Redis with and without EXPIREAT, without
// requiring another server version in the standard compose stack.
func TestRedisStore_ExpiryCommandAvailability(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping Redis integration tests in short mode")
	}
	for _, tc := range []struct {
		env      string
		disabled bool
	}{
		{"REDIS_LEGACY_ADDR", false},
		{"REDIS_EXPIRY_DISABLED_ADDR", true},
	} {
		t.Run(tc.env, func(t *testing.T) {
			addr := os.Getenv(tc.env)
			if addr == "" {
				t.Skipf("set %s to exercise command availability", tc.env)
			}
			ctx, cancel := context.WithTimeout(context.Background(), RedisTestTimeout)
			defer cancel()
			store, err := newRedisStore(ctx, RedisConfig{Addr: schemas.NewSecretVar(addr)}, bifrost.NewDefaultLogger(schemas.LogLevelError))
			require.NoError(t, err)
			defer store.Close(ctx, "")
			id := generateUUID()
			key := buildKey("TestRedisExpiryAvailability", id)
			defer store.Delete(ctx, "TestRedisExpiryAvailability", id)
			metadata := map[string]interface{}{"expires_at": time.Now().Add(time.Minute).Unix(), "response": "updated"}
			err = store.Add(ctx, "TestRedisExpiryAvailability", id, nil, metadata)
			if !tc.disabled {
				require.NoError(t, err)
				require.Positive(t, store.client.PTTL(ctx, key).Val())
				return
			}
			require.Error(t, err)
			require.True(t, redisKeyDeleted(ctx, store.client, key), "disabled expiry must not leave an immortal hash")
			require.NoError(t, store.client.HSet(ctx, key, "response", "original").Err())
			require.Error(t, store.Add(ctx, "TestRedisExpiryAvailability", id, nil, metadata))
			require.Equal(t, map[string]string{"response": "original"}, store.client.HGetAll(ctx, key).Val())
		})
	}
}

// The TLS/cluster fixtures need no search module to verify native hash expiry.
func TestRedisStore_ExpiryClientModes(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping Redis client-mode integration tests in short mode")
	}
	for _, tc := range []struct {
		name    string
		addr    string
		tls     bool
		cluster bool
	}{
		{"standalone", getEnvWithDefault("REDIS_ADDR", DefaultTestAddr), false, false},
		{"tls", getEnvWithDefault("REDIS_TLS_ADDR", "localhost:6380"), true, false},
		{"cluster", getEnvWithDefault("REDIS_CLUSTER_ADDR", "localhost:7000"), false, true},
		{"cluster tls", getEnvWithDefault("REDIS_CLUSTER_TLS_ADDR", "localhost:7100"), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := RedisConfig{Addr: schemas.NewSecretVar(tc.addr), ClusterMode: schemas.NewSecretVar(strconv.FormatBool(tc.cluster))}
			if tc.tls {
				config.UseTLS = schemas.NewSecretVar("true")
				config.CACertPEM = schemas.NewSecretVar(readTestCACert(t))
			}
			if !tc.tls && !tc.cluster {
				// The standalone fixture is NewRedisTestSetup's server, so it uses the same credentials.
				config.Username = schemas.NewSecretVar(os.Getenv("REDIS_USERNAME"))
				config.Password = schemas.NewSecretVar(os.Getenv("REDIS_PASSWORD"))
			}
			ctx, cancel := context.WithTimeout(context.Background(), RedisTestTimeout)
			defer cancel()
			store, err := newRedisStore(ctx, config, bifrost.NewDefaultLogger(schemas.LogLevelError))
			require.NoError(t, err)
			defer store.Close(ctx, "")
			id := generateUUID()
			key := buildKey("TestRedisExpiryModes", id)
			defer store.Delete(ctx, "TestRedisExpiryModes", id)
			expiresAt := time.Now().Add(2 * time.Second).Unix()
			require.NoError(t, store.Add(ctx, "TestRedisExpiryModes", id, nil, map[string]interface{}{"expires_at": expiresAt}))
			require.Positive(t, store.client.PTTL(ctx, key).Val())
			time.Sleep(time.Until(time.Unix(expiresAt, 0)))
			require.Eventually(t, func() bool { return redisKeyDeleted(ctx, store.client, key) }, time.Second, 10*time.Millisecond)
		})
	}
}

func BenchmarkRedisStore_Add(b *testing.B) {
	ctx := context.Background()
	store, err := newRedisStore(ctx, RedisConfig{
		Addr:     schemas.NewSecretVar(getEnvWithDefault("REDIS_ADDR", DefaultTestAddr)),
		Username: schemas.NewSecretVar(os.Getenv("REDIS_USERNAME")),
		Password: schemas.NewSecretVar(os.Getenv("REDIS_PASSWORD")),
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		b.Fatal(err)
	}
	defer store.Close(ctx, "")
	id := generateUUID()
	defer store.Delete(ctx, "BenchmarkRedisAdd", id)
	vector := make([]float32, RedisTestDimension)
	vector[0] = 1
	for _, withExpiry := range []bool{false, true} {
		b.Run(fmt.Sprintf("expires_at=%t", withExpiry), func(b *testing.B) {
			metadata := map[string]interface{}{"response": strings.Repeat("x", 22*1024)}
			if withExpiry {
				metadata["expires_at"] = time.Now().Add(time.Hour).Unix()
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if err := store.Add(ctx, "BenchmarkRedisAdd", id, vector, metadata); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestRedisStore_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewRedisTestSetup(t)
	defer setup.Cleanup(t)

	t.Run("Add and GetChunk", func(t *testing.T) {
		testKey := generateUUID()
		embedding := generateTestEmbedding(RedisTestDimension)
		metadata := map[string]interface{}{
			"type":   "document",
			"size":   1024,
			"public": true,
		}

		// Add object
		err := setup.Store.Add(setup.ctx, TestNamespace, testKey, embedding, metadata)
		require.NoError(t, err)

		// Small delay to ensure consistency
		time.Sleep(100 * time.Millisecond)

		// Get single chunk
		result, err := setup.Store.GetChunk(setup.ctx, TestNamespace, testKey)
		require.NoError(t, err)
		assert.NotEmpty(t, result)
		assert.Equal(t, "document", result.Properties["type"]) // Should contain metadata
	})

	t.Run("Add without embedding", func(t *testing.T) {
		testKey := generateUUID()
		metadata := map[string]interface{}{
			"type": "metadata-only",
		}

		// Add object without embedding
		err := setup.Store.Add(setup.ctx, TestNamespace, testKey, nil, metadata)
		require.NoError(t, err)

		time.Sleep(100 * time.Millisecond)

		// Retrieve it
		result, err := setup.Store.GetChunk(setup.ctx, TestNamespace, testKey)
		require.NoError(t, err)
		assert.Equal(t, "metadata-only", result.Properties["type"])
	})

	t.Run("GetChunks batch retrieval", func(t *testing.T) {
		// Add multiple objects
		keys := []string{generateUUID(), generateUUID(), generateUUID()}
		embeddings := [][]float32{
			generateTestEmbedding(RedisTestDimension),
			generateTestEmbedding(RedisTestDimension),
			nil,
		}
		metadata := []map[string]interface{}{
			{"type": "doc1", "size": 100},
			{"type": "doc2", "size": 200},
			{"type": "doc3", "size": 300},
		}

		for i, key := range keys {
			emb := embeddings[i]
			err := setup.Store.Add(setup.ctx, TestNamespace, key, emb, metadata[i])
			require.NoError(t, err)
		}

		time.Sleep(100 * time.Millisecond)

		// Get all chunks
		results, err := setup.Store.GetChunks(setup.ctx, TestNamespace, keys)
		require.NoError(t, err)
		assert.Len(t, results, 3)

		// Verify each result
		for i, result := range results {
			assert.Equal(t, keys[i], result.ID)
			assert.Equal(t, metadata[i]["type"], result.Properties["type"])
		}
	})
}

func TestRedisStore_FilteringScenarios(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewRedisTestSetup(t)
	defer setup.Cleanup(t)

	// Setup test data for filtering scenarios
	testData := []struct {
		key      string
		metadata map[string]interface{}
	}{
		{
			generateUUID(),
			map[string]interface{}{
				"type":   "pdf",
				"size":   1024,
				"public": true,
				"author": "alice",
			},
		},
		{
			generateUUID(),
			map[string]interface{}{
				"type":   "docx",
				"size":   2048,
				"public": false,
				"author": "bob",
			},
		},
		{
			generateUUID(),
			map[string]interface{}{
				"type":   "pdf",
				"size":   512,
				"public": true,
				"author": "alice",
			},
		},
		{
			generateUUID(),
			map[string]interface{}{
				"type":   "txt",
				"size":   256,
				"public": true,
				"author": "charlie",
			},
		},
	}

	filterFields := []string{"type", "size", "public", "author"}

	// Add all test data
	for _, item := range testData {
		embedding := generateTestEmbedding(RedisTestDimension)
		err := setup.Store.Add(setup.ctx, TestNamespace, item.key, embedding, item.metadata)
		require.NoError(t, err)
	}

	time.Sleep(500 * time.Millisecond) // Wait for consistency

	t.Run("Filter by numeric comparison", func(t *testing.T) {
		queries := []Query{
			{Field: "size", Operator: QueryOperatorGreaterThan, Value: 1000},
		}

		results, _, err := setup.Store.GetAll(setup.ctx, TestNamespace, queries, filterFields, nil, 10)
		require.NoError(t, err)
		assert.Len(t, results, 2) // doc1 (1024) and doc2 (2048)
	})

	t.Run("Filter by numeric equality", func(t *testing.T) {
		queries := []Query{
			{Field: "size", Operator: QueryOperatorEqual, Value: 1024},
		}

		results, _, err := setup.Store.GetAll(setup.ctx, TestNamespace, queries, filterFields, nil, 10)
		require.NoError(t, err)
		assert.Len(t, results, 1)
		assert.Equal(t, "1024", results[0].Properties["size"])
	})

	t.Run("Filter by numeric inequality", func(t *testing.T) {
		queries := []Query{
			{Field: "size", Operator: QueryOperatorNotEqual, Value: 1024},
		}

		results, _, err := setup.Store.GetAll(setup.ctx, TestNamespace, queries, filterFields, nil, 10)
		require.NoError(t, err)
		assert.Len(t, results, 3)
	})

	t.Run("Filter by boolean", func(t *testing.T) {
		queries := []Query{
			{Field: "public", Operator: QueryOperatorEqual, Value: true},
		}

		results, _, err := setup.Store.GetAll(setup.ctx, TestNamespace, queries, filterFields, nil, 10)
		require.NoError(t, err)
		assert.Len(t, results, 3) // doc1, doc3, doc4
	})

	t.Run("Multiple filters (AND)", func(t *testing.T) {
		queries := []Query{
			{Field: "type", Operator: QueryOperatorEqual, Value: "pdf"},
			{Field: "public", Operator: QueryOperatorEqual, Value: true},
		}

		results, _, err := setup.Store.GetAll(setup.ctx, TestNamespace, queries, filterFields, nil, 10)
		require.NoError(t, err)
		assert.Len(t, results, 2) // doc1 and doc3
	})

	t.Run("Complex multi-condition filter", func(t *testing.T) {
		queries := []Query{
			{Field: "author", Operator: QueryOperatorEqual, Value: "alice"},
			{Field: "size", Operator: QueryOperatorLessThan, Value: 2000},
			{Field: "public", Operator: QueryOperatorEqual, Value: true},
		}

		results, _, err := setup.Store.GetAll(setup.ctx, TestNamespace, queries, filterFields, nil, 10)
		require.NoError(t, err)
		assert.Len(t, results, 2) // doc1 and doc3 (both by alice, < 2000 size, public)
	})

	t.Run("Pagination test", func(t *testing.T) {
		// Test with limit of 2
		results, cursor, err := setup.Store.GetAll(setup.ctx, TestNamespace, nil, filterFields, nil, 2)
		require.NoError(t, err)
		assert.Len(t, results, 2)

		if cursor != nil {
			// Get next page
			nextResults, _, err := setup.Store.GetAll(setup.ctx, TestNamespace, nil, filterFields, cursor, 2)
			require.NoError(t, err)
			assert.LessOrEqual(t, len(nextResults), 2)
			t.Logf("First page: %d results, Next page: %d results", len(results), len(nextResults))
		}
	})

	t.Run("Scan fallback pagination is deterministic", func(t *testing.T) {
		firstPage, cursor, err := setup.Store.getAllByScan(setup.ctx, TestNamespace, nil, filterFields, nil, 2)
		require.NoError(t, err)
		require.Len(t, firstPage, 2)
		require.NotNil(t, cursor)

		secondPage, _, err := setup.Store.getAllByScan(setup.ctx, TestNamespace, nil, filterFields, cursor, 2)
		require.NoError(t, err)
		require.Len(t, secondPage, 2)

		combined := append(firstPage, secondPage...)
		for i := 1; i < len(combined); i++ {
			assert.LessOrEqual(t, combined[i-1].ID, combined[i].ID)
		}

		seen := make(map[string]struct{}, len(combined))
		for _, result := range combined {
			_, exists := seen[result.ID]
			assert.False(t, exists, "duplicate id across pages: %s", result.ID)
			seen[result.ID] = struct{}{}
		}
	})
}

func TestRedisStore_VectorSearch(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewRedisTestSetup(t)
	defer setup.Cleanup(t)

	// Add test documents with embeddings
	testDocs := []struct {
		key       string
		embedding []float32
		metadata  map[string]interface{}
	}{
		{
			generateUUID(),
			generateTestEmbedding(RedisTestDimension),
			map[string]interface{}{
				"type":     "tech",
				"category": "programming",
				"content":  "Go programming language",
			},
		},
		{
			generateUUID(),
			generateTestEmbedding(RedisTestDimension),
			map[string]interface{}{
				"type":     "tech",
				"category": "programming",
				"content":  "Python programming language",
			},
		},
		{
			generateUUID(),
			generateTestEmbedding(RedisTestDimension),
			map[string]interface{}{
				"type":     "sports",
				"category": "football",
				"content":  "Football match results",
			},
		},
	}

	for _, doc := range testDocs {
		err := setup.Store.Add(setup.ctx, TestNamespace, doc.key, doc.embedding, doc.metadata)
		require.NoError(t, err)
	}

	time.Sleep(500 * time.Millisecond)

	t.Run("Vector similarity search", func(t *testing.T) {
		// Search for similar content to the first document
		queryEmbedding := testDocs[0].embedding
		results, err := setup.Store.GetNearest(setup.ctx, TestNamespace, queryEmbedding, nil, []string{"type", "category", "content"}, 0.1, 10)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, len(results), 1)

		// Check that results have scores and are not nil
		require.NotEmpty(t, results)
		require.NotNil(t, results[0].Score)
		assert.InDelta(t, 1.0, *results[0].Score, 1e-4)
	})

	t.Run("Vector search with metadata filters", func(t *testing.T) {
		// Search for tech content only
		queries := []Query{
			{Field: "type", Operator: QueryOperatorEqual, Value: "tech"},
		}

		queryEmbedding := testDocs[0].embedding
		results, err := setup.Store.GetNearest(setup.ctx, TestNamespace, queryEmbedding, queries, []string{"type", "category", "content"}, 0.1, 10)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, len(results), 1)

		// All results should be tech type
		for _, result := range results {
			assert.Equal(t, "tech", result.Properties["type"])
		}
	})

	t.Run("Vector search with threshold", func(t *testing.T) {
		// Use a very high threshold to get only very similar results
		queryEmbedding := testDocs[0].embedding
		results, err := setup.Store.GetNearest(setup.ctx, TestNamespace, queryEmbedding, nil, []string{"type", "category", "content"}, 0.99, 10)
		require.NoError(t, err)
		// Should return fewer results due to high threshold
		t.Logf("High threshold search returned %d results", len(results))
	})

	t.Run("Vector search with special characters in tag filter", func(t *testing.T) {
		// Regression test for #5333: TAG values containing ":" (e.g. Ollama model
		// names like "gemma31b-q6:latest") or "/" (provider-prefixed models like
		// "openai/gpt-4o") must be escaped or FT.SEARCH fails with a syntax error
		// or silently returns no results.
		specialDocs := []struct {
			key       string
			embedding []float32
			model     string
		}{
			{generateUUID(), generateTestEmbedding(RedisTestDimension), "gemma31b-q6:latest"},
			{generateUUID(), generateTestEmbedding(RedisTestDimension), "openai/gpt-4o"},
		}

		for _, doc := range specialDocs {
			err := setup.Store.Add(setup.ctx, TestNamespace, doc.key, doc.embedding, map[string]interface{}{
				"type":  "tech",
				"model": doc.model,
			})
			require.NoError(t, err)
		}

		// Poll rather than sleep a fixed interval: RediSearch makes a new document
		// searchable slightly after the write returns, and under `go test ./...`
		// (many packages sharing one Redis) a fixed 500ms was occasionally too short,
		// so the search returned nothing. A query error still fails immediately,
		// since an unescaped value produces a syntax error, not a delay.
		for _, doc := range specialDocs {
			queries := []Query{
				{Field: "model", Operator: QueryOperatorEqual, Value: doc.model},
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				results, err := setup.Store.GetNearest(setup.ctx, TestNamespace, doc.embedding, queries, []string{"type", "model"}, 0.1, 10)
				require.NoError(t, err, "search must not fail for model %q", doc.model)
				if len(results) == 1 {
					assert.Equal(t, doc.model, results[0].Properties["model"])
					break
				}
				if time.Now().After(deadline) {
					require.Failf(t, "tagged doc not searchable", "expected exactly the doc tagged %q, got %d results after 5s", doc.model, len(results))
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
	})
}

func TestRedisStore_CompleteUseCases(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewRedisTestSetup(t)
	defer setup.Cleanup(t)

	t.Run("Document Storage & Retrieval Scenario", func(t *testing.T) {
		// Add documents with different types
		documents := []struct {
			key       string
			embedding []float32
			metadata  map[string]interface{}
		}{
			{
				generateUUID(),
				generateTestEmbedding(RedisTestDimension),
				map[string]interface{}{"type": "pdf", "size": 1024, "public": true},
			},
			{
				generateUUID(),
				generateTestEmbedding(RedisTestDimension),
				map[string]interface{}{"type": "docx", "size": 2048, "public": false},
			},
			{
				generateUUID(),
				generateTestEmbedding(RedisTestDimension),
				map[string]interface{}{"type": "pdf", "size": 512, "public": true},
			},
		}

		filterFields := []string{"type", "size", "public"}

		for _, doc := range documents {
			err := setup.Store.Add(setup.ctx, TestNamespace, doc.key, doc.embedding, doc.metadata)
			require.NoError(t, err)
		}

		time.Sleep(300 * time.Millisecond)

		// Test various retrieval patterns

		// Get PDF documents
		pdfQuery := []Query{{Field: "type", Operator: QueryOperatorEqual, Value: "pdf"}}
		results, _, err := setup.Store.GetAll(setup.ctx, TestNamespace, pdfQuery, filterFields, nil, 10)
		require.NoError(t, err)
		assert.Len(t, results, 2) // doc1, doc3

		// Get large documents (size > 1000)
		sizeQuery := []Query{{Field: "size", Operator: QueryOperatorGreaterThan, Value: 1000}}
		results, _, err = setup.Store.GetAll(setup.ctx, TestNamespace, sizeQuery, filterFields, nil, 10)
		require.NoError(t, err)
		assert.Len(t, results, 2) // doc1, doc2

		// Get public PDFs
		combinedQuery := []Query{
			{Field: "public", Operator: QueryOperatorEqual, Value: true},
			{Field: "type", Operator: QueryOperatorEqual, Value: "pdf"},
		}
		results, _, err = setup.Store.GetAll(setup.ctx, TestNamespace, combinedQuery, filterFields, nil, 10)
		require.NoError(t, err)
		assert.Len(t, results, 2) // doc1, doc3

		// Vector similarity search
		queryEmbedding := documents[0].embedding // Similar to doc1
		vectorResults, err := setup.Store.GetNearest(setup.ctx, TestNamespace, queryEmbedding, nil, filterFields, 0.8, 10)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, len(vectorResults), 1)
	})

	t.Run("Semantic Cache-like Workflow", func(t *testing.T) {
		// Add request-response pairs with parameters
		cacheEntries := []struct {
			key       string
			embedding []float32
			metadata  map[string]interface{}
		}{
			{
				generateUUID(),
				generateTestEmbedding(RedisTestDimension),
				map[string]interface{}{
					"request_hash":                       "abc123",
					"user":                               "u1",
					"lang":                               "en",
					"response":                           "answer1",
					"from_bifrost_semantic_cache_plugin": true,
				},
			},
			{
				generateUUID(),
				generateTestEmbedding(RedisTestDimension),
				map[string]interface{}{
					"request_hash":                       "def456",
					"user":                               "u1",
					"lang":                               "es",
					"response":                           "answer2",
					"from_bifrost_semantic_cache_plugin": true,
				},
			},
		}

		filterFields := []string{"request_hash", "user", "lang", "response", "from_bifrost_semantic_cache_plugin"}

		for _, entry := range cacheEntries {
			err := setup.Store.Add(setup.ctx, TestNamespace, entry.key, entry.embedding, entry.metadata)
			require.NoError(t, err)
		}

		time.Sleep(300 * time.Millisecond)

		// Test hash-based direct retrieval (exact match)
		hashQuery := []Query{{Field: "request_hash", Operator: QueryOperatorEqual, Value: "abc123"}}
		results, _, err := setup.Store.GetAll(setup.ctx, TestNamespace, hashQuery, filterFields, nil, 10)
		require.NoError(t, err)
		assert.Len(t, results, 1)

		// Test semantic search with user and language filters
		userLangFilter := []Query{
			{Field: "user", Operator: QueryOperatorEqual, Value: "u1"},
			{Field: "lang", Operator: QueryOperatorEqual, Value: "en"},
		}
		similarEmbedding := generateSimilarEmbedding(cacheEntries[0].embedding, 0.9)
		vectorResults, err := setup.Store.GetNearest(setup.ctx, TestNamespace, similarEmbedding, userLangFilter, filterFields, 0.7, 10)
		require.NoError(t, err)
		assert.Len(t, vectorResults, 1) // Should find English content for u1
	})
}

func TestRedisStore_DeleteOperations(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewRedisTestSetup(t)
	defer setup.Cleanup(t)

	t.Run("Delete single item", func(t *testing.T) {
		// Add an item
		key := generateUUID()
		embedding := generateTestEmbedding(RedisTestDimension)
		metadata := map[string]interface{}{"type": "test", "value": "delete_me"}

		err := setup.Store.Add(setup.ctx, TestNamespace, key, embedding, metadata)
		require.NoError(t, err)

		time.Sleep(100 * time.Millisecond)

		// Verify it exists
		result, err := setup.Store.GetChunk(setup.ctx, TestNamespace, key)
		require.NoError(t, err)
		assert.Equal(t, "test", result.Properties["type"])

		// Delete it
		err = setup.Store.Delete(setup.ctx, TestNamespace, key)
		require.NoError(t, err)

		// Verify it's gone
		_, err = setup.Store.GetChunk(setup.ctx, TestNamespace, key)
		assert.Error(t, err)
	})

	t.Run("DeleteAll with filters", func(t *testing.T) {
		// Add multiple items with different types
		testItems := []struct {
			key       string
			embedding []float32
			metadata  map[string]interface{}
		}{
			{
				generateUUID(),
				generateTestEmbedding(RedisTestDimension),
				map[string]interface{}{"type": "delete_me", "category": "test"},
			},
			{
				generateUUID(),
				generateTestEmbedding(RedisTestDimension),
				map[string]interface{}{"type": "delete_me", "category": "test"},
			},
			{
				generateUUID(),
				generateTestEmbedding(RedisTestDimension),
				map[string]interface{}{"type": "keep_me", "category": "test"},
			},
		}

		for _, item := range testItems {
			err := setup.Store.Add(setup.ctx, TestNamespace, item.key, item.embedding, item.metadata)
			require.NoError(t, err)
		}

		time.Sleep(300 * time.Millisecond)

		// Delete all items with type "delete_me"
		queries := []Query{
			{Field: "type", Operator: QueryOperatorEqual, Value: "delete_me"},
		}

		deleteResults, err := setup.Store.DeleteAll(setup.ctx, TestNamespace, queries)
		require.NoError(t, err)
		assert.Len(t, deleteResults, 2) // Should delete 2 items

		// Verify only "keep_me" items remain
		allResults, _, err := setup.Store.GetAll(setup.ctx, TestNamespace, nil, []string{"type"}, nil, 10)
		require.NoError(t, err)
		assert.Len(t, allResults, 1) // Only the "keep_me" item should remain
		assert.Equal(t, "keep_me", allResults[0].Properties["type"])
	})

	t.Run("DeleteAll with more than BatchLimit matches", func(t *testing.T) {
		const deleteCount = BatchLimit + 23
		for i := 0; i < deleteCount; i++ {
			err := setup.Store.Add(
				setup.ctx,
				TestNamespace,
				generateUUID(),
				generateTestEmbedding(RedisTestDimension),
				map[string]interface{}{"type": "delete_me_large", "category": "test"},
			)
			require.NoError(t, err)
		}

		keepID := generateUUID()
		err := setup.Store.Add(
			setup.ctx,
			TestNamespace,
			keepID,
			generateTestEmbedding(RedisTestDimension),
			map[string]interface{}{"type": "keep_large", "category": "test"},
		)
		require.NoError(t, err)

		time.Sleep(500 * time.Millisecond)

		deleteQuery := []Query{
			{Field: "type", Operator: QueryOperatorEqual, Value: "delete_me_large"},
		}
		beforeDelete, _, err := setup.Store.GetAll(setup.ctx, TestNamespace, deleteQuery, []string{"type"}, nil, 0)
		require.NoError(t, err)
		require.Len(t, beforeDelete, deleteCount)

		deleteResults, err := setup.Store.DeleteAll(setup.ctx, TestNamespace, deleteQuery)
		require.NoError(t, err)
		assert.Len(t, deleteResults, deleteCount)

		afterDelete, _, err := setup.Store.GetAll(setup.ctx, TestNamespace, deleteQuery, []string{"type"}, nil, 0)
		require.NoError(t, err)
		assert.Len(t, afterDelete, 0)

		keepDoc, err := setup.Store.GetChunk(setup.ctx, TestNamespace, keepID)
		require.NoError(t, err)
		assert.Equal(t, "keep_large", keepDoc.Properties["type"])
	})

	t.Run("getAllMatchingIDs returns matching ids", func(t *testing.T) {
		targetType := "ids_only_target"
		for i := 0; i < 3; i++ {
			err := setup.Store.Add(
				setup.ctx,
				TestNamespace,
				generateUUID(),
				generateTestEmbedding(RedisTestDimension),
				map[string]interface{}{"type": targetType, "category": "test"},
			)
			require.NoError(t, err)
		}
		err := setup.Store.Add(
			setup.ctx,
			TestNamespace,
			generateUUID(),
			generateTestEmbedding(RedisTestDimension),
			map[string]interface{}{"type": "ids_only_other", "category": "test"},
		)
		require.NoError(t, err)

		time.Sleep(300 * time.Millisecond)

		ids, err := setup.Store.getAllMatchingIDs(setup.ctx, TestNamespace, []Query{
			{Field: "type", Operator: QueryOperatorEqual, Value: targetType},
		})
		require.NoError(t, err)
		assert.Len(t, ids, 3)
		for _, id := range ids {
			assert.NotEmpty(t, id)
		}
	})
}

// ============================================================================
// INTERFACE COMPLIANCE TESTS
// ============================================================================

func TestRedisStore_InterfaceCompliance(t *testing.T) {
	// Verify that RedisStore implements VectorStore interface
	var _ VectorStore = (*RedisStore)(nil)
}

func TestVectorStoreFactory_Redis(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	logger := bifrost.NewDefaultLogger(schemas.LogLevelInfo)
	config := &Config{
		Enabled: true,
		Type:    VectorStoreTypeRedis,
		Config: RedisConfig{
			Addr:     schemas.NewSecretVar(getEnvWithDefault("REDIS_ADDR", DefaultTestAddr)),
			Username: schemas.NewSecretVar("env.REDIS_USERNAME"),
			Password: schemas.NewSecretVar("env.REDIS_PASSWORD"),
		},
	}

	store, err := NewVectorStore(context.Background(), config, logger)
	if err != nil {
		t.Skipf("Could not create Redis store: %v", err)
	}
	defer store.Close(context.Background(), TestNamespace)

	// Verify it's actually a RedisStore
	redisStore, ok := store.(*RedisStore)
	assert.True(t, ok)
	assert.NotNil(t, redisStore)
}

// ============================================================================
// ERROR HANDLING TESTS
// ============================================================================

func TestRedisStore_ErrorHandling(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewRedisTestSetup(t)
	defer setup.Cleanup(t)

	t.Run("GetChunk with non-existent key", func(t *testing.T) {
		_, err := setup.Store.GetChunk(setup.ctx, TestNamespace, "non-existent-key")
		assert.Error(t, err)
	})

	t.Run("Delete non-existent key is a no-op", func(t *testing.T) {
		// Every store treats deleting a missing id as success, so clearing an unknown cache
		// entry answers 200 whichever store backs it.
		err := setup.Store.Delete(setup.ctx, TestNamespace, "non-existent-key")
		assert.NoError(t, err)
	})

	t.Run("Add with empty ID", func(t *testing.T) {
		embedding := generateTestEmbedding(RedisTestDimension)
		metadata := map[string]interface{}{"type": "test"}

		err := setup.Store.Add(setup.ctx, TestNamespace, "", embedding, metadata)
		assert.Error(t, err)
	})

	t.Run("GetNearest with empty namespace", func(t *testing.T) {
		embedding := generateTestEmbedding(RedisTestDimension)
		_, err := setup.Store.GetNearest(setup.ctx, "", embedding, nil, []string{}, 0.8, 10)
		assert.Error(t, err)
	})
}

func TestRedisStore_NamespaceDimensionHandling(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewRedisTestSetup(t)
	defer setup.Cleanup(t)

	testNamespace := "TestDimensionHandling"

	t.Run("Recreate namespace with different dimension should not crash", func(t *testing.T) {
		properties := map[string]VectorStoreProperties{
			"type": {DataType: VectorStorePropertyTypeString},
			"test": {DataType: VectorStorePropertyTypeString},
		}

		// Step 1: Create namespace with dimension 512
		err := setup.Store.CreateNamespace(setup.ctx, testNamespace, 512, properties)
		require.NoError(t, err)

		// Add a document with 512-dimensional embedding
		embedding512 := generateTestEmbedding(512)
		metadata := map[string]interface{}{
			"type": "test_doc",
			"test": "dimension_512",
		}

		err = setup.Store.Add(setup.ctx, testNamespace, "test-key-512", embedding512, metadata)
		require.NoError(t, err)

		// Verify it was added
		result, err := setup.Store.GetChunk(setup.ctx, testNamespace, "test-key-512")
		require.NoError(t, err)
		assert.Equal(t, "dimension_512", result.Properties["test"])

		// Step 2: Delete the namespace
		err = setup.Store.DeleteNamespace(setup.ctx, testNamespace)
		require.NoError(t, err)
		assert.Empty(t, setup.Store.getNamespaceFieldTypes(testNamespace))

		// Step 3: Create namespace with same name but different dimension - should not crash
		err = setup.Store.CreateNamespace(setup.ctx, testNamespace, 1024, properties)
		require.NoError(t, err)

		// Add a document with 1024-dimensional embedding
		embedding1024 := generateTestEmbedding(1024)
		metadata1024 := map[string]interface{}{
			"type": "test_doc",
			"test": "dimension_1024",
		}

		err = setup.Store.Add(setup.ctx, testNamespace, "test-key-1024", embedding1024, metadata1024)
		require.NoError(t, err)

		// Verify new document exists
		result, err = setup.Store.GetChunk(setup.ctx, testNamespace, "test-key-1024")
		require.NoError(t, err)
		assert.Equal(t, "dimension_1024", result.Properties["test"])

		// Verify vector search works with new dimension
		vectorResults, err := setup.Store.GetNearest(setup.ctx, testNamespace, embedding1024, nil, []string{"type", "test"}, 0.8, 10)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, len(vectorResults), 1)
		assert.NotNil(t, vectorResults[0].Score)

		// Cleanup
		err = setup.Store.DeleteNamespace(setup.ctx, testNamespace)
		if err != nil {
			t.Logf("Warning: Failed to cleanup namespace: %v", err)
		}
		assert.Empty(t, setup.Store.getNamespaceFieldTypes(testNamespace))
	})
}

func TestEncodeDecodeTagValue(t *testing.T) {
	for _, value := range []string{"gpt-5.6-luna", "openai/gpt-4o", "gemma31b-q6:latest", "plain", "", "héllo"} {
		encoded := encodeTagValue(value)
		assert.Equal(t, value, decodeTagValue(encoded), "roundtrip %q", value)
		for _, c := range encoded {
			assert.True(t, (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f'),
				"encoded %q must need no escaping, got %q", value, encoded)
		}
		assert.Equal(t, encoded, escapeSearchValue(encoded), "encoded %q must be escape-invariant", value)
	}

	// Values written before encoding was introduced are passed through.
	assert.Equal(t, "gpt-5.6-luna", decodeTagValue("gpt-5.6-luna"))
	assert.Equal(t, "zzz", decodeTagValue("zzz"))
}

func TestBuildRedisQueryCondition_FilterableTagUsesHex(t *testing.T) {
	fieldProps := map[string]VectorStoreProperties{
		"model":    {DataType: VectorStorePropertyTypeString, Filterable: true},
		"response": {DataType: VectorStorePropertyTypeString},
		"expires":  {DataType: VectorStorePropertyTypeInteger, Filterable: true},
	}
	hexModel := encodeTagValue("gpt-5.6-luna")

	tests := []struct {
		name        string
		query       Query
		expected    string
		noBackslash bool
	}{
		{
			name:        "filterable tag is hex encoded, never escaped",
			query:       Query{Field: "model", Operator: QueryOperatorEqual, Value: "gpt-5.6-luna"},
			expected:    "@model:{" + hexModel + "}",
			noBackslash: true,
		},
		{
			name:        "filterable tag negation is hex encoded",
			query:       Query{Field: "model", Operator: QueryOperatorNotEqual, Value: "gpt-5.6-luna"},
			expected:    "-@model:{" + hexModel + "}",
			noBackslash: true,
		},
		{
			name:        "contains any hex encodes each value",
			query:       Query{Field: "model", Operator: QueryOperatorContainsAny, Value: []interface{}{"a:b", "c/d"}},
			expected:    "(@model:{" + encodeTagValue("a:b") + "} | @model:{" + encodeTagValue("c/d") + "})",
			noBackslash: true,
		},
		{
			name:     "non-filterable field keeps escaping",
			query:    Query{Field: "response", Operator: QueryOperatorEqual, Value: "gpt-5.6-luna"},
			expected: `@response:{gpt\-5\.6\-luna}`,
		},
		{
			name:     "filterable integer stays a numeric range",
			query:    Query{Field: "expires", Operator: QueryOperatorEqual, Value: 1700000000},
			expected: "@expires:[1700000000 1700000000]",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildRedisQueryCondition(tt.query, fieldProps)
			assert.Equal(t, tt.expected, got)
			if tt.noBackslash {
				assert.NotContains(t, got, `\`, "filterable tag queries must contain no backslashes")
			}
		})
	}
}

// A search stops at MAXSEARCHRESULTS, 10,000 by default, and a read that
// pages past it gets an empty page back - the same thing the end of the
// namespace looks like. A caller reading a namespace out with its vectors was
// handed 10,000 of 10,450 entries and no error. That read walks the keys now,
// which has no such ceiling.
func TestRedisStore_VectorReadGoesPastTheSearchLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}
	setup := NewRedisTestSetup(t)
	defer setup.Cleanup(t)

	const dimension, entries = 8, RedisMaxSearchResults + 450
	namespace := "deep_read_" + generateUUID()
	require.NoError(t, setup.Store.CreateNamespace(setup.ctx, namespace, dimension, map[string]VectorStoreProperties{
		"seq": {DataType: VectorStorePropertyTypeInteger, Description: "sequence"},
	}))
	defer func() { _ = setup.Store.DeleteNamespace(context.Background(), namespace) }()

	for index := 0; index < entries; index++ {
		vector := make([]float32, dimension)
		vector[index%dimension] = 1
		require.NoError(t, setup.Store.Add(setup.ctx, namespace, fmt.Sprintf("entry-%06d", index), vector, map[string]interface{}{"seq": int64(index)}))
	}

	seen := map[string]struct{}{}
	var cursor *string
	for pages := 0; ; pages++ {
		require.Less(t, pages, entries, "paging did not end")
		results, next, err := setup.Store.GetAll(WithIncludeVectors(setup.ctx), namespace, nil, []string{"seq"}, cursor, 200)
		require.NoError(t, err)
		for _, result := range results {
			require.Len(t, result.Vector, dimension)
			seen[result.ID] = struct{}{}
		}
		if next == nil {
			break
		}
		cursor = next
	}
	require.Len(t, seen, entries)
}

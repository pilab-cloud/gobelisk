package cmd

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"connectrpc.com/connect"

	"github.com/devopshaven/gobelisk/gen/go/gobelisk/v1"
	"github.com/devopshaven/gobelisk/gen/go/gobelisk/v1/gobeliskv1connect"
	"github.com/spf13/cobra"
)

var (
	rpcAddr  string
	rpcToken string
	rpcCA    string
	rpcCert  string
	rpcKey   string
)

// apiConn holds the HTTP transport so commands can release idle connections
// with the same defer shape the old gRPC client had.
type apiConn struct{ transport *http.Transport }

func (c *apiConn) Close() error {
	c.transport.CloseIdleConnections()
	return nil
}

// dialRPC builds a Connect client for the management API. The Connect
// protocol runs over plain HTTP(S); gRPC endpoints still work because the
// server speaks gRPC, gRPC-Web and Connect on the same port.
func dialRPC() (gobeliskv1connect.ManagementClient, *apiConn, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 4

	if rpcCA != "" || (rpcCert != "" && rpcKey != "") {
		tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if rpcCA != "" {
			pem, err := os.ReadFile(rpcCA)
			if err != nil {
				return nil, nil, err
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, nil, fmt.Errorf("no certificates in %s", rpcCA)
			}
			tlsCfg.RootCAs = pool
		}
		if rpcCert != "" && rpcKey != "" {
			cert, err := tls.LoadX509KeyPair(rpcCert, rpcKey)
			if err != nil {
				return nil, nil, err
			}
			tlsCfg.Certificates = []tls.Certificate{cert}
		}
		transport.TLSClientConfig = tlsCfg
	}

	base := rpcAddr
	if !strings.Contains(base, "://") {
		scheme := "http://"
		if rpcCA != "" || (rpcCert != "" && rpcKey != "") {
			scheme = "https://"
		}
		base = scheme + base
	}
	base = strings.TrimRight(base, "/")

	var opts []connect.ClientOption
	if rpcToken != "" {
		opts = append(opts, connect.WithInterceptors(connect.UnaryInterceptorFunc(
			func(next connect.UnaryFunc) connect.UnaryFunc {
				return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
					req.Header().Set("Authorization", "Bearer "+rpcToken)
					return next(ctx, req)
				}
			},
		)))
	}

	httpClient := &http.Client{Transport: transport, Timeout: 30 * time.Second}
	client := gobeliskv1connect.NewManagementClient(httpClient, base, opts...)
	return client, &apiConn{transport: transport}, nil
}

var manageCmd = &cobra.Command{
	Use:   "manage",
	Short: "manage gobelisk server over gRPC",
}

var statusCmd = &cobra.Command{
	Use:   "status",
	Short: "show server status",
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.Status(context.Background(), connect.NewRequest(&gobeliskv1.StatusRequest{}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		fmt.Printf("host: %s\nport: %d\n", resp.Msg.Host, resp.Msg.Port)
	},
}

var usersCmd = &cobra.Command{
	Use:   "users",
	Short: "manage users",
}

var usersListCmd = &cobra.Command{
	Use: "list",
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.ListUsers(context.Background(), connect.NewRequest(&gobeliskv1.ListUsersRequest{}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		for u, p := range resp.Msg.Users {
			fmt.Printf("%s: %s\n", u, p)
		}
	},
}

var usersAddCmd = &cobra.Command{
	Use:  "add <user> <password>",
	Args: cobra.ExactArgs(2),
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.AddUser(context.Background(), connect.NewRequest(&gobeliskv1.AddUserRequest{User: args[0], Password: args[1]}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		fmt.Println(resp.Msg.Message)
	},
}

var usersRemoveCmd = &cobra.Command{
	Use:  "remove <user>",
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.RemoveUser(context.Background(), connect.NewRequest(&gobeliskv1.RemoveUserRequest{User: args[0]}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		fmt.Println(resp.Msg.Message)
	},
}

var configCmd = &cobra.Command{
	Use:   "config",
	Short: "manage config",
}

var configGetCmd = &cobra.Command{
	Use: "get",
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.GetConfig(context.Background(), connect.NewRequest(&gobeliskv1.GetConfigRequest{}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		fmt.Println(resp.Msg.Yaml)
	},
}

var configSetCmd = &cobra.Command{
	Use:  "set <file>",
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		data, err := os.ReadFile(args[0])
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.SetConfig(context.Background(), connect.NewRequest(&gobeliskv1.SetConfigRequest{Yaml: string(data)}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		fmt.Println(resp.Msg.Message)
	},
}

var configReloadCmd = &cobra.Command{
	Use: "reload",
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.ReloadConfig(context.Background(), connect.NewRequest(&gobeliskv1.ReloadConfigRequest{}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		fmt.Println(resp.Msg.Message)
	},
}

var dialplanCmd = &cobra.Command{
	Use:   "dialplan",
	Short: "manage dialplan",
}

var dialplanGetCmd = &cobra.Command{
	Use: "get",
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.GetDialPlan(context.Background(), connect.NewRequest(&gobeliskv1.GetDialPlanRequest{}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		fmt.Println(resp.Msg.Text)
	},
}

var dialplanSetCmd = &cobra.Command{
	Use:  "set <file>",
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		data, err := os.ReadFile(args[0])
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.SetDialPlan(context.Background(), connect.NewRequest(&gobeliskv1.SetDialPlanRequest{Text: string(data)}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		fmt.Println(resp.Msg.Message)
	},
}

var extensionsCmd = &cobra.Command{
	Use:   "extensions",
	Short: "manage extensions",
}

var extensionsListCmd = &cobra.Command{
	Use: "list",
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.ListExtensions(context.Background(), connect.NewRequest(&gobeliskv1.ListExtensionsRequest{}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		for ext, contact := range resp.Msg.Extensions {
			fmt.Printf("%s: %s\n", ext, contact)
		}
	},
}

var extensionsGetCmd = &cobra.Command{
	Use:  "get <extension>",
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.GetExtension(context.Background(), connect.NewRequest(&gobeliskv1.GetExtensionRequest{Extension: args[0]}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		fmt.Println(resp.Msg.Contact)
	},
}

var extensionsCreateCmd = &cobra.Command{
	Use:  "create <extension> <contact>",
	Args: cobra.ExactArgs(2),
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.CreateExtension(context.Background(), connect.NewRequest(&gobeliskv1.CreateExtensionRequest{Extension: args[0], Contact: args[1]}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		fmt.Println(resp.Msg.Message)
	},
}

var extensionsUpdateCmd = &cobra.Command{
	Use:  "update <extension> <contact>",
	Args: cobra.ExactArgs(2),
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.UpdateExtension(context.Background(), connect.NewRequest(&gobeliskv1.UpdateExtensionRequest{Extension: args[0], Contact: args[1]}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		fmt.Println(resp.Msg.Message)
	},
}

var roomsCmd = &cobra.Command{Use: "rooms", Short: "manage rooms"}
var roomsListCmd = &cobra.Command{
	Use: "list",
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.ListRooms(context.Background(), connect.NewRequest(&gobeliskv1.ListRoomsRequest{}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		for _, r := range resp.Msg.Rooms {
			fmt.Println(r)
		}
	},
}
var roomsCreateCmd = &cobra.Command{
	Use: "create <name>", Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.CreateRoom(context.Background(), connect.NewRequest(&gobeliskv1.CreateRoomRequest{Name: args[0]}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		fmt.Println(resp.Msg.Message)
	},
}
var roomsRemoveCmd = &cobra.Command{
	Use: "remove <name>", Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.RemoveRoom(context.Background(), connect.NewRequest(&gobeliskv1.RemoveRoomRequest{Name: args[0]}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		fmt.Println(resp.Msg.Message)
	},
}

var meetingsCmd = &cobra.Command{Use: "meetings", Short: "manage meetings"}
var meetingsListCmd = &cobra.Command{
	Use: "list",
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.ListMeetings(context.Background(), connect.NewRequest(&gobeliskv1.ListMeetingsRequest{}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		for k, v := range resp.Msg.Meetings {
			fmt.Printf("%s: %s\n", k, v)
		}
	},
}
var meetingsCreateCmd = &cobra.Command{
	Use: "create <name> <extension>", Args: cobra.ExactArgs(2),
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.CreateMeeting(context.Background(), connect.NewRequest(&gobeliskv1.CreateMeetingRequest{Name: args[0], Extension: args[1]}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		fmt.Println(resp.Msg.Message)
	},
}
var meetingsRemoveCmd = &cobra.Command{
	Use: "remove <name>", Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.RemoveMeeting(context.Background(), connect.NewRequest(&gobeliskv1.RemoveMeetingRequest{Name: args[0]}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		fmt.Println(resp.Msg.Message)
	},
}

var extensionsRemoveCmd = &cobra.Command{
	Use:  "remove <extension>",
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.RemoveExtension(context.Background(), connect.NewRequest(&gobeliskv1.RemoveExtensionRequest{Extension: args[0]}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		fmt.Println(resp.Msg.Message)
	},
}

var callsCmd = &cobra.Command{
	Use:   "calls",
	Short: "manage calls",
}

var callsListCmd = &cobra.Command{
	Use: "list",
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.ListCalls(context.Background(), connect.NewRequest(&gobeliskv1.ListCallsRequest{}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		for _, c := range resp.Msg.CallIds {
			fmt.Println(c)
		}
	},
}

var queuesCmd = &cobra.Command{Use: "queues", Short: "queue statistics"}

var queuesStatsCmd = &cobra.Command{
	Use:   "stats",
	Short: "show live queue SLA counters",
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.ListQueueStats(context.Background(), connect.NewRequest(&gobeliskv1.ListQueueStatsRequest{}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "QUEUE\tOFFERED\tANSWERED\tABANDONED\tOVERFLOWED\tAVG WAIT\tMAX WAIT\tSERVICE LEVEL")
		for _, q := range resp.Msg.Queues {
			avg := time.Duration(0)
			if q.Offered > 0 {
				avg = time.Duration(q.TotalWaitMs/q.Offered) * time.Millisecond
			}
			fmt.Fprintf(w, "%s\t%d\t%d\t%d\t%d\t%s\t%s\t%.1f%%\n",
				q.Name, q.Offered, q.Answered, q.Abandoned, q.Overflowed,
				avg.Round(time.Second), (time.Duration(q.MaxWaitMs) * time.Millisecond).Round(time.Second),
				q.ServiceLevel*100)
		}
		_ = w.Flush()
	},
}

var voiceCmd = &cobra.Command{Use: "voice", Short: "voice tools"}
var genPromptCmd = &cobra.Command{
	Use:  "generate <text> [voice] [output]",
	Args: cobra.MinimumNArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		text := args[0]
		voice := "anna"
		out := "/tmp/prompt.wav"
		if len(args) > 1 {
			voice = args[1]
		}
		if len(args) > 2 {
			out = args[2]
		}
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.GeneratePrompt(context.Background(), connect.NewRequest(&gobeliskv1.GeneratePromptRequest{Text: text, Voice: voice, OutputPath: out}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		fmt.Println("generated:", resp.Msg.Path)
	},
}
var transcribeCmd = &cobra.Command{
	Use:  "transcribe <audio_path>",
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		client, conn, err := dialRPC()
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		defer func() { _ = conn.Close() }()
		resp, err := client.TranscribeAudio(context.Background(), connect.NewRequest(&gobeliskv1.TranscribeAudioRequest{AudioPath: args[0]}))
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		fmt.Println(resp.Msg.Text)
	},
}

func init() {
	rootCmd.PersistentFlags().StringVar(&rpcAddr, "rpc-addr", "127.0.0.1:9090", "management API address (host:port or URL)")
	rootCmd.PersistentFlags().StringVar(&rpcToken, "rpc-token", "", "management API bearer token")
	rootCmd.PersistentFlags().StringVar(&rpcCA, "rpc-ca", "", "CA bundle for a TLS management API (implies https)")
	rootCmd.PersistentFlags().StringVar(&rpcCert, "rpc-cert", "", "client certificate for mTLS")
	rootCmd.PersistentFlags().StringVar(&rpcKey, "rpc-key", "", "client key for mTLS")

	manageCmd.AddCommand(statusCmd)
	usersCmd.AddCommand(usersListCmd, usersAddCmd, usersRemoveCmd)
	configCmd.AddCommand(configGetCmd, configSetCmd, configReloadCmd)
	dialplanCmd.AddCommand(dialplanGetCmd, dialplanSetCmd)
	callsCmd.AddCommand(callsListCmd)
	extensionsCmd.AddCommand(extensionsListCmd, extensionsGetCmd, extensionsCreateCmd, extensionsUpdateCmd, extensionsRemoveCmd)
	voiceCmd.AddCommand(genPromptCmd, transcribeCmd)
	roomsCmd.AddCommand(roomsListCmd, roomsCreateCmd, roomsRemoveCmd)
	meetingsCmd.AddCommand(meetingsListCmd, meetingsCreateCmd, meetingsRemoveCmd)
	queuesCmd.AddCommand(queuesStatsCmd)
	manageCmd.AddCommand(usersCmd, configCmd, dialplanCmd, callsCmd, extensionsCmd, roomsCmd, meetingsCmd, queuesCmd, voiceCmd)
	rootCmd.AddCommand(manageCmd)
}

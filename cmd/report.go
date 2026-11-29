package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"text/tabwriter"
	"time"

	"github.com/devopshaven/gobelisk/pkg/cdr"
	"github.com/devopshaven/gobelisk/pkg/report"
	"github.com/spf13/cobra"
)

var (
	reportFile   string
	reportAsJSON bool
	reportFrom   string
	reportTo     string
)

// reportCmd summarises a CDR file written by cdr.exporter (GOBELISK-50).
var reportCmd = &cobra.Command{
	Use:   "report",
	Short: "Summarise call detail records from a CDR file",
	Long: `Summarise call detail records from a CDR file.

Reads the CSV written by the "csv" CDR exporter (cdr.exporter in the config)
and prints totals, answer rate and average durations, broken down by
extension, trunk, queue and direction.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		var (
			in  io.Reader
			err error
		)
		if reportFile == "-" {
			in = os.Stdin
		} else {
			f, err := os.Open(reportFile)
			if err != nil {
				return err
			}
			defer f.Close()
			in = f
		}

		records, err := cdr.ReadCSV(in)
		if err != nil {
			return fmt.Errorf("read %s: %w", reportFile, err)
		}

		from, err := parseBound(reportFrom, false)
		if err != nil {
			return fmt.Errorf("--from: %w", err)
		}
		to, err := parseBound(reportTo, true)
		if err != nil {
			return fmt.Errorf("--to: %w", err)
		}

		summary := report.Aggregate(records, from, to)
		if reportAsJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(summary)
		}
		printSummary(summary)
		return nil
	},
}

// parseBound accepts RFC3339 or a date. A date used as an upper bound means the
// end of that day, so --to 2026-11-29 includes the whole day.
func parseBound(value string, upper bool) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t, nil
	}
	t, err := time.Parse("2006-01-02", value)
	if err != nil {
		return time.Time{}, err
	}
	if upper {
		t = t.Add(24*time.Hour - time.Second)
	}
	return t, nil
}

func printSummary(s report.Summary) {
	fmt.Printf("Calls: %d   answered: %d   missed: %d   answer rate: %.1f%%\n",
		s.Total, s.Answered, s.Missed, s.AnswerRate*100)
	fmt.Printf("Average duration: %s   average wait: %s\n", round(s.AvgDuration), round(s.AvgWait))
	if !s.First.IsZero() {
		fmt.Printf("Range: %s .. %s\n", s.First.Format(time.RFC3339), s.Last.Format(time.RFC3339))
	}

	printBuckets("By extension", s.ByExtension)
	printBuckets("By trunk", s.ByTrunk)
	printBuckets("By queue", s.ByQueue)
	printBuckets("By direction", s.ByDirection)
}

func printBuckets(title string, m map[string]report.Bucket) {
	if len(m) == 0 {
		return
	}
	fmt.Printf("\n%s\n", title)
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "  KEY\tCALLS\tANSWERED\tMISSED\tAVG DURATION\tAVG WAIT")
	for _, key := range report.SortedKeys(m) {
		b := m[key]
		fmt.Fprintf(w, "  %s\t%d\t%d\t%d\t%s\t%s\n",
			key, b.Total, b.Answered, b.Missed, round(b.AvgDuration), round(b.AvgWait))
	}
	_ = w.Flush()
}

func round(d time.Duration) time.Duration {
	return d.Round(time.Second)
}

func init() {
	reportCmd.Flags().StringVarP(&reportFile, "file", "f", "cdrs.csv", "CDR csv file to read (- for stdin)")
	reportCmd.Flags().BoolVar(&reportAsJSON, "json", false, "print the report as JSON")
	reportCmd.Flags().StringVar(&reportFrom, "from", "", "include calls starting at or after this RFC3339 time or date")
	reportCmd.Flags().StringVar(&reportTo, "to", "", "include calls starting at or before this RFC3339 time or date")
	rootCmd.AddCommand(reportCmd)
}

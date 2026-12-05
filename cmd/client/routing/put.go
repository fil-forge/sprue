package routing

import (
	"fmt"
	"strings"

	routingcmds "github.com/fil-forge/libforge/commands/routing"
	"github.com/fil-forge/sprue/cmd/client/lib"
	"github.com/fil-forge/ucantone/did"
	"github.com/spf13/cobra"
)

var putCmd = &cobra.Command{
	Use:   "put <policy-did> <node-did>[=<region>/<site>/<enclosure>/<disk>]...",
	Short: "Replace the candidate storage nodes of a routing policy",
	Long: "Replace the candidate storage nodes of a routing policy.\n\n" +
		"The policy is created on its first put. Every node must be a storage\n" +
		"provider registered with the service.\n\n" +
		"A node may be followed by = and its failure domain path, widest first,\n" +
		"with / between the entries. --level names the entry stripes are spread\n" +
		"across, counting from 0: 2 is the enclosure. With --level every node\n" +
		"needs a path that reaches it.",
	Example: "  put did:key:zPolicy did:web:a.example=us-east/site-1/enc-1/disk-1 " +
		"did:web:b.example=us-east/site-1/enc-2/disk-1 --level 2",
	Args: cobra.MinimumNArgs(2),
	RunE: doPut,
}

func init() {
	putCmd.Flags().Uint64("level", 0, "index of the path entry stripes are spread across")
}

func doPut(cmd *cobra.Command, args []string) error {
	c, _, _, _ := lib.InitClient(cmd)

	policy, err := did.Parse(args[0])
	cobra.CheckErr(err)

	nodes := make(map[did.DID]routingcmds.Candidate, len(args)-1)
	for _, arg := range args[1:] {
		node, candidate, err := parseCandidate(arg)
		cobra.CheckErr(err)
		nodes[node] = candidate
	}

	var level *uint64
	if cmd.Flags().Changed("level") {
		l, err := cmd.Flags().GetUint64("level")
		cobra.CheckErr(err)
		level = &l
	}

	_, err = c.RoutingPut(cmd.Context(), policy, nodes, level, proofStore(cmd))
	cobra.CheckErr(err)

	cmd.Println("Routing policy put successfully")
	return nil
}

// parseCandidate parses a node DID, optionally followed by = and the node's
// failure domain path with / between its entries.
func parseCandidate(arg string) (did.DID, routingcmds.Candidate, error) {
	nodeStr, pathStr, hasPath := strings.Cut(arg, "=")
	node, err := did.Parse(nodeStr)
	if err != nil {
		return did.DID{}, routingcmds.Candidate{}, fmt.Errorf("parsing node DID %q: %w", nodeStr, err)
	}
	if !hasPath {
		return node, routingcmds.Candidate{}, nil
	}
	path := strings.Split(pathStr, "/")
	for _, entry := range path {
		if entry == "" {
			return did.DID{}, routingcmds.Candidate{}, fmt.Errorf("path %q of node %s has an empty entry", pathStr, node)
		}
	}
	return node, routingcmds.Candidate{Path: path}, nil
}

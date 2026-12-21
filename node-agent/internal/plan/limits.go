package plan

import (
	"github.com/berops/claudie/node-agent/internal/action"
	"github.com/berops/claudie/node-agent/internal/action/limits"
	"github.com/berops/claudie/node-agent/internal/action/systemd"
	pb "github.com/berops/claudie/proto/pb/spec/nodeagent"
)

func (p *Planner) limits(_ []*pb.NodeSpec, desired *pb.NodeSpec) Plan {
	nofile := desired.GetLimits().GetNofile()
	return Plan{
		Task{
			Name: "limit open files of sessions",
			Actions: []action.Action{
				limits.NewSetSessionNofile(p.host, nofile),
				limits.NewEnablePamLimits(p.host, nofile),
			},
		},
		Task{
			Name: "limit open files of services",
			Actions: []action.Action{
				limits.NewSetServiceNofile(p.host, nofile),
				systemd.NewReload(p.host),
			},
		},
	}
}

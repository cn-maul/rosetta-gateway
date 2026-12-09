package dataplane

import (
	"strings"

	"github.com/cn-maul/rosetta-gateway/internal/ingress"
	"github.com/cn-maul/rosetta-gateway/internal/protocol"
	"github.com/cn-maul/rosetta-gateway/internal/routing"
	"github.com/cn-maul/rosetta-gateway/internal/store"
	"github.com/cn-maul/rosetta-gateway/internal/upstream"
)

func (h *Handler) selectAttemptCandidates(dst []routing.Candidate, resolution routing.Resolution, clients *upstream.ClientView, req *ingress.Request, binding continuationBinding, bound bool, limit int) []routing.Candidate {
	dst = dst[:0]
	failover := resolution.Route.FailoverEnabled
	count := resolution.Len()
	if req.PreviousResponseID != "" || req.Native != nil && len(req.Native.CompactionRefs) != 0 {
		if !bound {
			return dst
		}
		for index := range count {
			candidate := resolution.Candidate(index)
			if candidate.TargetID == binding.targetID && candidate.Provider.ID == binding.providerID &&
				strings.TrimSpace(candidate.Endpoint()) == binding.endpoint && candidate.UpstreamModel.ModelID == binding.modelID &&
				effectiveProviderProtocol(clients, candidate) == protocol.Response && compatibleCandidate(req, candidate, protocol.Response) {
				return append(dst, candidate)
			}
		}
		return dst
	}
	if !failover {
		count = min(count, 1)
	}

	if limit <= 0 || limit > count {
		limit = count
	}
	foundAvailable := false
	for index := range count {
		candidate := resolution.Candidate(index)
		if (req.OutputFormat == "json_object" || req.Native != nil) && !compatibleCandidate(req, candidate, effectiveProviderProtocol(clients, candidate)) {
			continue
		}
		if failover && !h.pool.TargetAvailable(candidate.TargetID) {
			if !foundAvailable && len(dst) < limit {
				dst = append(dst, candidate)
			}
			continue
		}
		if !foundAvailable {
			dst = dst[:0]
			foundAvailable = true
		}
		dst = append(dst, candidate)
		if len(dst) == limit {
			break
		}
	}
	return dst
}

func compatibleCandidate(request *ingress.Request, candidate routing.Candidate, wire string) bool {
	if request.Native != nil && (request.Native.Compact || request.Native.DecodeError != nil || len(request.Native.CompactionRefs) != 0) {
		return request.UseNative(candidate.UpstreamModel, wire)
	}
	return request.OutputFormat != "json_object" || wire != protocol.Anthropic
}

// recordCommittedOutcome applies the terminal attempt to target/credential
// health. It is intentionally the only place where a committed response
// chooses success, neutral completion, or upstream failure.
func recordCommittedOutcome(pool *upstream.Pool, d LaneDecision, targetID, credID string, token upstream.ProbeToken, threshold int) {
	switch {
	case d.PenalizeUpstream:
		pool.RecordTargetFailure(targetID, token, threshold)
	case d.NeutralUpstream:
		// 只归还半开探测名额，不动 consecutiveFails。
		//
		// 不能走下面的 RecordTargetSuccess：那会把这个目标既有的连续失败
		// 清零。上游返回脏数据时清零，等于「坏一次成功一次」的目标永远
		// 熔断不了，熔断器被自己的成功路径绕过了。
		// 也不能按失败记（见 OutcomeCommittedMalformed 的说明）。
		pool.ReleaseTargetProbe(targetID, token)
	default:
		pool.RecordTargetSuccess(targetID, token)
		pool.RecordCredentialSuccess(credID)
	}
}

// committedKindFor 决定一次已提交的流该归到哪一类终态。
//
// 主判据是落库的 status，只有一个例外需要看 code：同样落成 status=error 的
// 已提交失败里，「上游在终止事件上给出自相矛盾的数据」必须与「上游写到一半
// 断了/回了错误」分开——前者是上游实现缺陷（元数据脏），不构成目标不可用的
// 证据，按普通失败记账会让一家中转被三次请求熔断（见
// OutcomeCommittedMalformed）。
func committedKindFor(status, errorCode string) OutcomeKind {
	switch status {
	case store.UsageStatusOK:
		return OutcomeCommittedSuccess
	case store.UsageStatusOverflow:
		return OutcomeGatewayOverflow
	case store.UsageStatusTimeout:
		return OutcomeGatewayTimeout
	case store.UsageStatusCanceled:
		return OutcomeClientAborted
	case store.UsageStatusError, store.UsageStatusTruncated:
		if errorCode == errorCodeStreamMalformed {
			return OutcomeCommittedMalformed
		}
		return OutcomeCommittedPartial
	default:
		return OutcomeCommittedPartial
	}
}

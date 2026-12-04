package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	"github.com/berops/claudie/internal/loggerutils"
	"github.com/berops/claudie/internal/natsutils"
	"github.com/berops/claudie/proto/pb/spec"
	"github.com/berops/claudie/services/manager/internal/store"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"google.golang.org/protobuf/proto"
)

func (s *Service) Handler(msg jetstream.Msg) {
	handler := func() {
		stores := Stores{
			store: s.store,
			wake:  s.wakePending,
		}
		handlerInner(
			AckWait,
			s.done,
			msg,
			stores,
		)
	}

	s.nts.inFlight.Go(handler)
}

func handlerInner(
	ackWait time.Duration,
	done chan struct{},
	msg jetstream.Msg,
	stores Stores,
) {
	var (
		inputManifestName = msg.Headers().Get(natsutils.InputManifestName)
		clusterName       = msg.Headers().Get(natsutils.ClusterName)

		logger = log.With().
			Str(natsutils.InputManifestName, inputManifestName).
			Str(natsutils.ClusterName, clusterName).
			Str(natsutils.WorkID, msg.Headers().Get(natsutils.WorkID)).
			Str(natsutils.Stage, msg.Headers().Get(natsutils.Stage)).
			Str(nats.MsgIdHdr, msg.Headers().Get(nats.MsgIdHdr)).
			Str("msg-from-subject", msg.Subject()).
			Logger()
	)

	work, err := WorkFromMessage(msg.Subject(), msg.Headers(), msg.Data())
	if err != nil {
		logger.Err(err).Msg("Message pulled from jetstream is invalid, won't process")
		discard(logger, msg)
		return
	}

	if err := msg.InProgress(); err != nil {
		logger.Warn().Msg("Failed to perform first Progress refresh")
	}

	var (
		// perform InProgress notification every 10th of an interval of the whole `ackWait`.
		refreshTime    = max(ackWait*10/100, 100*time.Millisecond)
		processingDone = make(chan struct{})
		ctx, cancel    = context.WithCancel(context.Background())
	)

	ctx = loggerutils.With(ctx, logger)

	go func() {
		// on both task finished and service being killed, cancel the context.
		defer cancel()

		for {
			select {
			case <-processingDone:
				logger.Debug().Msg("Task finished processing")
				return
			case <-done:
				logger.Debug().Msg("Service being shutdown")
				return
			case <-time.After(refreshTime):
				logger.Debug().Msg("Issuing InProgress refresh of the task")
				if err := msg.InProgress(); err != nil {
					logger.Err(err).Msg("Failed to issue InProgress refresh of the task")
				}
			}
		}
	}()

	acknowledge := ProcessTask(ctx, stores, work)

	close(processingDone)
	<-ctx.Done()

	if !acknowledge {
		logger.
			Warn().
			Msg("Processing task ended resulted in not acknowledging it, sending a NAK and waiting for re-delivery")

		if err := msg.Nak(); err != nil {
			logger.Err(err).Msg("Failed to send NAK, will wait for [AckWait] to expire")
		}
		return
	}

	var (
		retries  = 5
		deadline = time.Now().Add(1 * time.Minute)
	)

	ctx, cancel = context.WithDeadline(context.Background(), deadline)
	defer cancel()

	for range retries {
		if err = msg.DoubleAck(ctx); err == nil {
			break
		}

		jitter := 1*time.Millisecond + (time.Duration(rand.IntN(100)) * time.Millisecond)
		time.Sleep(jitter)
	}

	if err != nil {
		logger.
			Err(err).
			Msg("Failed to acknowledge message after processing it, will wait for [AckWait] to expire for re-delivery")
	}

	logger.Info().Msg("Task processed")
}

func discard(logger zerolog.Logger, msg jetstream.Msg) {
	logger.Warn().Msg("Discarding received message")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := msg.DoubleAck(ctx); err != nil {
		logger.Err(err).Msg("failed to discard message, will wait for [AckWait] to expire for the re-delivery")
	}
}

// WorkFromMessage parses the result of a stage of a task replied by a worker.
func WorkFromMessage(subject string, headers nats.Header, data []byte) (Work, error) {
	// Messages are in the format (ID)-(SUBJECT)-(STAGE), this is to avoid duplicate
	// messageId by NATS as the task moves through the pipeline, thus parse the ID.
	parsedID := strings.Split(headers.Get(nats.MsgIdHdr), fmt.Sprintf("-%v-", subject))
	if len(parsedID) < 2 {
		parsedID = []string{parsedID[0], "unknown"}
	}

	work := Work{
		InputManifest: headers.Get(natsutils.InputManifestName),
		Cluster:       headers.Get(natsutils.ClusterName),
		TaskID:        headers.Get(natsutils.WorkID),
	}

	switch {
	case work.InputManifest == "":
		return Work{}, errors.New("missing [InputManifestName]")
	case work.Cluster == "":
		return Work{}, errors.New("missing [ClusterName]")
	case work.TaskID == "":
		return Work{}, errors.New("missing ID of the task for which it was scheduled")
	}

	stage, err := strconv.ParseInt(parsedID[1], 10, 64)
	if err != nil || stage < 0 || stage > math.MaxUint32 {
		return Work{}, errors.New("invalid stage")
	}
	work.TaskStage = uint32(stage)

	kind, ok := taskStageFromNatsSubject(subject)
	if !ok {
		return Work{}, errors.New("unknown subject")
	}
	work.Stage = kind

	var result spec.TaskResult
	if err := proto.Unmarshal(data, &result); err != nil {
		return Work{}, fmt.Errorf("failed to unmarshal result: %w", err)
	}
	work.Result = &result

	return work, nil
}

// Maps the [natsutils.DefaultSubjects] to the [store.StageKind],
// Since we listen on multiple subjects we need to know from which
// stage the message came from, thus we simply do an inverse operation
// that was done in watchers.go:[messageForStage] function.
func taskStageFromNatsSubject(subject string) (store.StageKind, bool) {
	switch subject {
	case natsutils.TerraformerResponse:
		return store.Terraformer, true
	case natsutils.AnsiblerResponse:
		return store.Ansibler, true
	case natsutils.KuberResponse:
		return store.Kuber, true
	default:
		return store.Unknown, false
	}
}

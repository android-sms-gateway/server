package push

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/android-sms-gateway/client-go/smsgateway"
	cacheFactory "github.com/android-sms-gateway/server/internal/sms-gateway/cache"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/push/client"
	"github.com/go-core-fx/cachefx/cache"
	"github.com/samber/lo"

	"go.uber.org/zap"
)

const (
	cachePrefixEvents    = "events:"
	cachePrefixBlacklist = "blacklist:"
)

type Service struct {
	config Config

	client    client.Client
	events    cache.Cache
	blacklist cache.Cache

	metrics *metrics
	logger  *zap.Logger
}

func New(
	config Config,
	client client.Client,
	cacheFactory cacheFactory.Factory,
	metrics *metrics,
	logger *zap.Logger,
) (*Service, error) {
	events, err := cacheFactory.New(cachePrefixEvents)
	if err != nil {
		return nil, fmt.Errorf("failed to create events cache: %w", err)
	}

	blacklist, err := cacheFactory.New(cachePrefixBlacklist)
	if err != nil {
		return nil, fmt.Errorf("failed to create blacklist cache: %w", err)
	}

	config = config.normalize()

	return &Service{
		config: config,

		client:    client,
		events:    events,
		blacklist: blacklist,

		metrics: metrics,
		logger:  logger,
	}, nil
}

// Run starts a ticker that triggers the sendAll function every debounce interval.
// It runs indefinitely until the provided context is canceled.
func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(s.config.Debounce)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.sendAll(ctx)
		}
	}
}

// Enqueue adds the data to the cache and immediately sends all messages if the debounce is 0.
func (s *Service) Enqueue(token string, tokenType smsgateway.PushTokenType, event Event) error {
	ctx, cancel := context.WithTimeout(context.Background(), cacheTimeout)
	defer cancel()

	blacklistKey := string(normalizeTokenType(tokenType)) + ":" + token
	if _, err := s.blacklist.Get(ctx, blacklistKey); err == nil {
		s.metrics.IncBlacklist(BlacklistOperationSkipped)
		s.logger.Debug("Skipping blacklisted token",
			zap.String("token", token),
			zap.String("event", string(event.Type)),
		)
		return nil
	}

	wrapper := eventWrapper{
		Token:     token,
		TokenType: tokenType,
		Event:     event,
		Retries:   0,
	}
	wrapperData, err := wrapper.serialize()
	if err != nil {
		s.metrics.IncError(1)
		return fmt.Errorf("failed to serialize event wrapper: %w", err)
	}

	if setErr := s.events.Set(ctx, wrapper.key(), wrapperData); setErr != nil {
		s.metrics.IncError(1)
		return fmt.Errorf("failed to add message to cache: %w", setErr)
	}

	s.metrics.IncEnqueued(string(event.Type))

	return nil
}

// sendAll sends messages to all targets from the cache after initializing the service.
func (s *Service) sendAll(ctx context.Context) {
	rawEvents, err := s.events.Drain(ctx)
	if err != nil {
		s.logger.Error("failed to drain cache", zap.Error(err))
		return
	}

	if len(rawEvents) == 0 {
		return
	}

	wrappers := lo.FilterMap(
		lo.Values(rawEvents),
		func(value []byte, _ int) (*eventWrapper, bool) {
			wrapper := new(eventWrapper)
			if wrapErr := wrapper.deserialize(value); wrapErr != nil {
				s.metrics.IncError(1)
				s.logger.Error("failed to deserialize event wrapper", zap.Binary("value", value), zap.Error(wrapErr))
				return nil, false
			}

			return wrapper, true
		},
	)

	messages := lo.Map(
		wrappers,
		func(wrapper *eventWrapper, _ int) client.Message {
			return client.Message{
				Token:     wrapper.Token,
				TokenType: wrapper.TokenType,
				Event:     wrapper.Event,
			}
		},
	)

	totalMessages := len(messages)
	if totalMessages == 0 {
		return
	}

	s.logger.Info("sending messages", zap.Int("total", totalMessages))

	sendCtx, cancel := context.WithTimeout(ctx, batchTimeout)
	defer cancel()
	errs, err := s.client.Send(sendCtx, messages)
	if len(errs) == 0 && err == nil {
		s.logger.Info("messages sent successfully", zap.Int("total", totalMessages))
		return
	}

	if err != nil {
		s.metrics.IncError(totalMessages)
		s.logger.Error("failed to send messages", zap.Int("total", totalMessages), zap.Error(err))

		failed := make([]failedEvent, 0, len(wrappers))
		for _, wrapper := range wrappers {
			failed = append(failed, failedEvent{wrapper: wrapper, err: err})
		}
		s.retry(ctx, failed)
		return
	}

	failed := make([]failedEvent, 0, len(errs))
	for index, sendErr := range errs {
		if sendErr == nil {
			continue
		}

		s.logger.Error("failed to send message",
			zap.String("token", wrappers[index].Token),
			zap.Error(sendErr),
		)
		failed = append(failed, failedEvent{wrapper: wrappers[index], err: sendErr})
	}

	if len(failed) == 0 {
		return
	}

	s.metrics.IncError(len(failed))
	s.logger.Error("failed to send messages", zap.Int("total", totalMessages), zap.Int("failed", len(failed)))

	s.retry(ctx, failed)
}

func (s *Service) retry(ctx context.Context, events []failedEvent) {
	for _, item := range events {
		if errors.Is(item.err, client.ErrPermanent) {
			s.blacklistToken(ctx, item.wrapper, item.err)
			continue
		}

		item.wrapper.Retries++
		if item.wrapper.Retries >= maxRetries {
			s.metrics.IncError(1)
			s.logger.Error("dropping push event after retries",
				zap.String("token", item.wrapper.Token),
				zap.String("event", string(item.wrapper.Event.Type)),
				zap.Int("retries", item.wrapper.Retries),
				zap.Error(item.err),
			)
			continue
		}

		s.requeue(ctx, item.wrapper)
	}
}

func (s *Service) blacklistToken(ctx context.Context, wrapper *eventWrapper, reason error) {
	blacklistKey := string(normalizeTokenType(wrapper.TokenType)) + ":" + wrapper.Token

	setCtx, cancel := context.WithTimeout(ctx, cacheTimeout)
	defer cancel()

	if err := s.blacklist.Set(setCtx, blacklistKey, []byte{}, cache.WithTTL(blacklistTimeout)); err != nil {
		s.logger.Warn("failed to blacklist", zap.String("token", wrapper.Token), zap.Error(err))
		return
	}

	s.metrics.IncBlacklist(BlacklistOperationAdded)
	s.logger.Warn("blacklisting token",
		zap.String("token", wrapper.Token),
		zap.String("event", string(wrapper.Event.Type)),
		zap.Duration("ttl", blacklistTimeout),
		zap.Error(reason),
	)
}

func (s *Service) requeue(ctx context.Context, wrapper *eventWrapper) {
	wrapperData, err := wrapper.serialize()
	if err != nil {
		s.metrics.IncError(1)
		s.logger.Error("failed to serialize event wrapper", zap.Error(err))
		return
	}

	setCtx, cancel := context.WithTimeout(ctx, cacheTimeout)
	defer cancel()

	if setErr := s.events.SetOrFail(setCtx, wrapper.key(), wrapperData); setErr != nil {
		s.logger.Warn("failed to set message to cache", zap.String("key", wrapper.key()), zap.Error(setErr))
		return
	}

	s.metrics.IncRetry()
}

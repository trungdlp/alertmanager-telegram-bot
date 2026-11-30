// Package metrics defines the Prometheus collectors. Labels are kept low-cardinality:
// alertmanager names come from config, never from alert payloads. The label is called
// "alertmanager" (not "instance") so it does not clash with the scrape target label.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/version"
)

const ns = "amtg"

// Metrics groups all collectors.
type Metrics struct {
	Registry              *prometheus.Registry
	WebhooksReceived      *prometheus.CounterVec
	WebhookDuration       *prometheus.HistogramVec
	NotificationsSent     *prometheus.CounterVec
	NotificationsFailed   *prometheus.CounterVec
	NotificationsDeduped  *prometheus.CounterVec
	TelegramAPIErrors     *prometheus.CounterVec
	TelegramRequests      *prometheus.CounterVec
	Retries               *prometheus.CounterVec
	CallbackDuration      *prometheus.HistogramVec
	Callbacks             *prometheus.CounterVec
	Commands              *prometheus.CounterVec
	SilencesCreated       *prometheus.CounterVec
	SilencesExpired       *prometheus.CounterVec
	AlertmanagerAPIErrors *prometheus.CounterVec
	AlertmanagerUp        *prometheus.GaugeVec
	QueueDepth            prometheus.Gauge
	QueueCapacity         prometheus.Gauge
}

// New creates and registers collectors on a fresh registry.
func New() *Metrics {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	m := &Metrics{
		Registry: reg,
		WebhooksReceived: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "webhooks_received_total",
			Help: "Alertmanager webhook requests by instance and outcome."}, []string{"alertmanager", "status"}),
		WebhookDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{Namespace: ns, Name: "webhook_duration_seconds",
			Help: "Time to accept an Alertmanager webhook request.", Buckets: prometheus.ExponentialBuckets(0.001, 4, 8)}, []string{"alertmanager"}),
		NotificationsSent: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "notifications_sent_total",
			Help: "Notifications delivered to Telegram."}, []string{"alertmanager"}),
		NotificationsFailed: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "notifications_failed_total",
			Help: "Notifications that could not be delivered after retries."}, []string{"alertmanager"}),
		NotificationsDeduped: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "notifications_deduplicated_total",
			Help: "Notifications suppressed as duplicates."}, []string{"alertmanager"}),
		TelegramAPIErrors: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "telegram_api_errors_total",
			Help: "Telegram Bot API errors by method and class."}, []string{"method", "code_class"}),
		TelegramRequests: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "telegram_requests_total",
			Help: "Telegram Bot API requests by method."}, []string{"method"}),
		Retries: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "retries_total",
			Help: "Retries of outgoing requests."}, []string{"target"}),
		CallbackDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{Namespace: ns, Name: "callback_duration_seconds",
			Help: "Time to handle an inline button press.", Buckets: prometheus.ExponentialBuckets(0.01, 3, 8)}, []string{"action"}),
		Callbacks: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "callbacks_total",
			Help: "Inline button presses by action and result."}, []string{"action", "result"}),
		Commands: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "commands_total",
			Help: "Bot commands by command and result."}, []string{"command", "result"}),
		SilencesCreated: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "silences_created_total",
			Help: "Silences created or extended in Alertmanager."}, []string{"alertmanager"}),
		SilencesExpired: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "silences_expired_total",
			Help: "Silences expired from Telegram."}, []string{"alertmanager"}),
		AlertmanagerAPIErrors: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "alertmanager_api_errors_total",
			Help: "Alertmanager API errors by instance and operation."}, []string{"alertmanager", "op"}),
		AlertmanagerUp: prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: ns, Name: "alertmanager_up",
			Help: "1 when the last Alertmanager API call succeeded."}, []string{"alertmanager"}),
		QueueDepth: prometheus.NewGauge(prometheus.GaugeOpts{Namespace: ns, Name: "queue_depth",
			Help: "Notifications waiting to be delivered."}),
		QueueCapacity: prometheus.NewGauge(prometheus.GaugeOpts{Namespace: ns, Name: "queue_capacity",
			Help: "Notification queue capacity."}),
	}
	build := prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: ns, Name: "build_info", Help: "Build information."},
		[]string{"version", "commit"})
	build.WithLabelValues(version.Version, version.Commit).Set(1)
	reg.MustRegister(build, m.WebhooksReceived, m.WebhookDuration, m.NotificationsSent, m.NotificationsFailed,
		m.NotificationsDeduped, m.TelegramAPIErrors, m.TelegramRequests, m.Retries, m.CallbackDuration, m.Callbacks,
		m.Commands, m.SilencesCreated, m.SilencesExpired, m.AlertmanagerAPIErrors, m.AlertmanagerUp, m.QueueDepth,
		m.QueueCapacity)
	return m
}

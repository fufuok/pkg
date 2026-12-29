package engine

import (
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/fufuok/pkg/config"
	"github.com/fufuok/pkg/web/internal/enginetest"
)

// TestStartCert 验证证书不可用时的监听, 告警和退出行为, 用例由两个引擎共用.
func TestStartCert(t *testing.T) {
	setup := func(app *fiber.App) *fiber.App { return app }
	enginetest.TestCert(t, "TestStartCert", enginetest.Engine{
		Groups: func(sms config.WebConf) {
			RunGroups(ServerGroup{Name: "ding", Setup: setup}, ServerGroup{Name: "sms", WebConf: sms, Setup: setup})
		},
		Run:       func(conf ...config.WebConf) { Run(setup, conf...) },
		Listeners: servers.Listeners,
	})
}

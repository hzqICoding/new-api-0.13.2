package controller

import (
	"errors"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/cachepolicy"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"net/http"
	"sync"
)

var cachePolicyWriter sync.Mutex

func CarpoolCacheReadPolicy(c *gin.Context) {
	if c.Request.Method == http.MethodGet {
		c.JSON(200, gin.H{"success": true, "data": billing_setting.CacheReadPolicy()})
		return
	}
	var change cachepolicy.Change
	if err := c.ShouldBindJSON(&change); err != nil || change.Expected == nil || change.Policy.Validate() != nil {
		c.JSON(400, gin.H{"success": false, "message": "Invalid cache pricing policy"})
		return
	}
	cachePolicyWriter.Lock()
	defer cachePolicyWriter.Unlock()
	cur := billing_setting.CacheReadPolicy()
	next := change.Policy
	if *change.Expected != cur.Revision || next.Revision <= cur.Revision {
		c.JSON(409, gin.H{"success": false, "message": "Policy revision changed"})
		return
	}
	data, err := common.Marshal(next)
	if err != nil {
		c.Status(500)
		return
	}
	name := billing_setting.CacheReadOption
	var old model.Option
	err = model.DB.Where(&model.Option{Key: name}).First(&old).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound) && cur.Revision == 0:
		err = model.DB.Create(&model.Option{Key: name, Value: string(data)}).Error
	case err == nil:
		var stored cachepolicy.Policy
		if common.UnmarshalJsonStr(old.Value, &stored) != nil || stored.Revision != cur.Revision {
			c.Status(409)
			return
		}
		q := model.DB.Model(&model.Option{}).Where(&old).Update("value", string(data))
		err = q.Error
		if err == nil && q.RowsAffected != 1 {
			c.Status(409)
			return
		}
	}
	if err != nil {
		c.Status(500)
		return
	}
	common.OptionMapRWMutex.Lock()
	common.OptionMap[name] = string(data)
	common.OptionMapRWMutex.Unlock()
	c.JSON(200, gin.H{"success": true, "data": next})
}

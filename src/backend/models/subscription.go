package models

import "magitrickle/utils/intID"

type SubscriptionRule struct {
	ID     intID.ID `yaml:"id"`
	Rule   string   `yaml:"rule"`
	Type   string   `yaml:"type"`
	Enable bool     `yaml:"enable"`
}

type Subscription struct {
	ID            intID.ID            `yaml:"id"`
	Name          string              `yaml:"name"`
	Interface     string              `yaml:"interface"`
	Enable        bool                `yaml:"enable"`
	URL           string              `yaml:"url"`
	Interval      uint32              `yaml:"interval"`
	LastUpdate    uint32              `yaml:"last_update"`
	LastCheck     uint32              `yaml:"-"`
	RulesRevision string              `yaml:"-"` // last automatic change, scoped to this process
	Generation    string              `yaml:"-"` // new after creation and every successful sync; a list requested before that is outdated
	Rules         []*SubscriptionRule `yaml:"rules"`
}

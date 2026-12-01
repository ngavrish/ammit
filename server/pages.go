package main

import "encoding/json"

type pageDef struct {
	Key     string `json:"key"`
	Path    string `json:"path"`
	Tab     string `json:"tab"`
	AllTime bool   `json:"allTime"`
	spec    func() chartSpec
}

var pages = []pageDef{
	{Key: "runs", Path: "/ammit/runs", Tab: "Runs", spec: panelsOf},
	{Key: "window", Path: "/ammit/window", Tab: "A window", spec: panelsOf},
	{Key: "lifetime", Path: "/ammit/lifetime", Tab: "All time", AllTime: true, spec: lifetimeOf},
	{Key: "heal", Path: "/ammit/heal", Tab: "Heal", AllTime: true, spec: healOf},
	{Key: "model", Path: "/ammit/model", Tab: "Model", AllTime: true, spec: modelOf},
}

func pageOf(key string) *pageDef {
	for index := range pages {
		if pages[index].Key == key {
			return &pages[index]
		}
	}
	return nil
}

func pagesJSON() string {
	encoded, _ := json.Marshal(pages)
	return string(encoded)
}

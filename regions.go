package main

type regionInfo struct {
	Name      string   `json:"name"`
	PatchURL  string   `json:"patch_url"`
	URLType   string   `json:"url_type"`
	Passwords []string `json:"-"`
}

// Legacy region presets copied from oldjs; custom clients can use password_env.
var regions = map[string]regionInfo{
	"korea":     {"Korea", "http://lostsagakr-cdn.valofe.com/lostsaga_service/client/", "cdn", []string{"iosuccess#@", "XrFrI0%3BF%!0Dcx$30-"}},
	"indonesia": {"Indonesia", "http://patch.lostsaga.co.id/", "standard", []string{"T*$f40FRjfoe*(fl304d"}},
	"us":        {"North America", "http://patch.lostsaga.com/", "standard", []string{"eE39DkE!%E0"}},
	"eu":        {"Europe", "http://update.lostsaga.eu/patch", "update", []string{"Efedf12-Asv"}},
	"japan":     {"Japan", "http://update.lostsaga.jp/patch", "update", []string{"EDgei%^df930%#fj!_=]"}},
	"thailand":  {"Thailand", "http://update.lostsaga.in.th/patch", "update", []string{"K3$dls49YU#$#eoE3054"}},
	"taiwan":    {"Taiwan", "http://update.lostsaga.com.tw/patch", "update", []string{"iUT38#@49vnFdjf)(4sg"}},
	"singapore": {"Singapore", "http://update.lostsaga.sg/patch", "update", []string{"eE39DkE!%E0"}},
	"latin":     {"Latin America", "http://update.lostsaga.lat/patch", "update", []string{"dus!qhdaksl"}},
	"china":     {"China", "http://update.lostsaga.cn/patch", "update", []string{"-)4TRfkl-41$%dgkrm05"}},
	"germany":   {"Germany", "http://update.lostsaga.de/patch", "update", []string{"+=Rt80kKoe1~%#OT93Nk"}},
}

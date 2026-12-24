package yearrecap

import "github.com/Bengo-Hub/httpware/recap"

// Wording of Maskani's own card keys. Shared keys (best_month and the rest) are worded in
// httpware/recap so every service says them alike.
func init() {
	recap.RegisterCopy("maskani_collected",
		recap.Copy{Title: "Collected", Caption: "Residents and buyers paid {display} in {year}."},
		recap.Copy{Title: "Makusanyo", Caption: "Wakazi na wanunuzi walilipa {display} mwaka {year}."})
	recap.RegisterCopy("maskani_collection_rate",
		recap.Copy{Title: "Collection rate", Caption: "{display} of what was billed was paid."},
		recap.Copy{Title: "Kiwango cha makusanyo", Caption: "{display} ya kilichotozwa kililipwa."})
	recap.RegisterCopy("maskani_occupancy",
		recap.Copy{Title: "Occupancy", Caption: "{display} of units are occupied today."},
		recap.Copy{Title: "Nyumba zenye wakazi", Caption: "{display} ya nyumba zina wakazi leo."})
	recap.RegisterCopy("maskani_requests_closed",
		recap.Copy{Title: "Requests resolved", Caption: "{display} maintenance requests were closed."},
		recap.Copy{Title: "Maombi yaliyoshughulikiwa", Caption: "Maombi {display} ya matengenezo yalikamilishwa."})
	recap.RegisterCopy("maskani_contracts",
		recap.Copy{Title: "Sales signed", Caption: "{display} sale contracts were signed."},
		recap.Copy{Title: "Mauzo yaliyosainiwa", Caption: "Mikataba {display} ya mauzo ilisainiwa."})
	recap.RegisterCopy("maskani_sales_value",
		recap.Copy{Title: "Sales value", Caption: "Units worth {display} were sold."},
		recap.Copy{Title: "Thamani ya mauzo", Caption: "Nyumba zenye thamani ya {display} ziliuzwa."})
	recap.RegisterCopy("maskani_growth",
		recap.Copy{Title: "Against last year", Caption: "Collections were {change} than the same months last year."},
		recap.Copy{Title: "Ukilinganisha na mwaka jana", Caption: "Makusanyo yalikuwa {change} kuliko miezi hiyo mwaka jana."})
}

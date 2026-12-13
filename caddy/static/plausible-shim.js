// Served as analytics.kometa.wiki/js/script.js. Pages that still carry the old
// Plausible tag get GoatCounter instead; pages that have both tags are left alone.
;(function () {
	'use strict';
	var endpoint = 'https://stats.kometa.wiki/count'
	var queue = []

	function send(name, opts) {
		var props = (opts && opts.props) || {}
		window.goatcounter.count({path: name, title: props.search_term || name, event: true})
	}
	// Custom events, e.g. plausible('Search', {props: {search_term: '...'}}).
	var prior = (window.plausible && window.plausible.q) || []
	window.plausible = function (name, opts) {
		if (name === 'pageview' || name === 'engagement') return
		if (window.goatcounter && window.goatcounter.count) send(name, opts)
		else queue.push([name, opts])
	}
	for (var i = 0; i < prior.length; i++) window.plausible.apply(null, prior[i])

	function flush() {
		while (queue.length && window.goatcounter && window.goatcounter.count)
			send.apply(null, queue.shift())
	}
	var existing = document.querySelector('script[data-goatcounter]')
	if (existing) { existing.addEventListener('load', flush); return }

	var s = document.createElement('script')
	s.async = true
	s.src = 'https://stats.kometa.wiki/count.js'
	s.dataset.goatcounter = endpoint
	s.addEventListener('load', flush)
	document.head.appendChild(s)
})();

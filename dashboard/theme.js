// Sets the light or dark theme before the page is drawn: the saved choice, else the system's.
(function () {
	var saved = null;
	try { saved = localStorage.getItem('tunnelout-theme'); } catch (e) { /* storage blocked */ }
	var dark = saved ? saved === 'dark' : window.matchMedia('(prefers-color-scheme: dark)').matches;
	document.documentElement.dataset.theme = dark ? 'dark' : 'light';
})();

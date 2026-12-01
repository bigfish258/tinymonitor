(() => {
  const root = document.documentElement;
  const scheme = document.querySelector('meta[name="color-scheme"]');
  const key = 'tinymonitor.reader-theme';
  const isLight = theme => theme === 'warm' || theme === 'sea' || theme === 'berry';
  let siteTheme = root.dataset.theme;
  let override = null, lastLight = null, preview = null, button;

  try {
    const saved = JSON.parse(localStorage.getItem(key));
    if (saved?.override === 'night' || isLight(saved?.override)) override = saved.override;
    if (isLight(saved?.lastLight)) lastLight = saved.lastLight;
  } catch {}

  function remember() {
    try { localStorage.setItem(key, JSON.stringify({override, lastLight})); } catch {}
  }

  function paint() {
    const readerTheme = override ?? siteTheme;
    if (isLight(readerTheme) && readerTheme !== lastLight) {
      lastLight = readerTheme;
      remember();
    }
    const theme = preview ?? readerTheme;
    const dark = theme === 'night';
    if (root.dataset.theme !== theme) {
      root.dataset.theme = theme;
      document.dispatchEvent(new Event('tinymonitor-theme-change'));
    }
    scheme.content = dark ? 'dark' : 'light';
    if (button) {
      button.setAttribute('aria-pressed', String(dark));
      button.title = dark ? '关闭深色模式' : '开启深色模式';
    }
  }

  window.TinyMonitorTheme = {
    attach(control) {
      button = control;
      paint();
    },
    setSiteTheme(theme) {
      siteTheme = theme;
      paint();
    },
    setPreview(theme) {
      preview = theme;
      paint();
    },
    toggle() {
      const pausedPreview = preview !== null;
      preview = null;
      if (root.dataset.theme === 'night') {
        const light = lastLight ?? (isLight(siteTheme) ? siteTheme : 'warm');
        override = light === siteTheme ? null : light;
      } else {
        override = 'night';
      }
      remember();
      paint();
      return pausedPreview;
    },
  };
  paint();
})();

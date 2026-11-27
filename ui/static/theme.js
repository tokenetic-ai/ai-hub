/* Loaded in the head, before the page paints, so it never flashes the wrong
   theme. A file rather than inline script: the page's Content-Security-Policy
   runs scripts only from AI Hub's own files. */
try { document.documentElement.setAttribute('data-theme', localStorage.getItem('aihub-theme') || 'dark'); } catch (e) { document.documentElement.setAttribute('data-theme', 'dark'); }

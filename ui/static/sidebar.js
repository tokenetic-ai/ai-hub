/* Loaded first thing inside .app, before the sidebar paints, so a collapsed
   sidebar doesn't flash open (a file for the same reason as theme.js). */
try { var sb = localStorage.getItem('aihub-sidebar'); if (sb === 'collapsed' || (!sb && innerWidth < 1100)) document.currentScript.parentElement.classList.add('sb-collapsed'); } catch (e) {}

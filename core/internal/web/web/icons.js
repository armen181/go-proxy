// GoProxy web UI — inline SVG icon registry. Every icon is a 24x24 stroke
// icon (currentColor) so the shell can tint them freely. No external assets.
(function () {
  'use strict';

  var PATHS = {
    dashboard: '<rect x="3" y="3" width="7" height="9" rx="1.5"/><rect x="14" y="3" width="7" height="5" rx="1.5"/><rect x="14" y="12" width="7" height="9" rx="1.5"/><rect x="3" y="16" width="7" height="5" rx="1.5"/>',
    chart: '<path d="M4 20V10"/><path d="M10 20V4"/><path d="M16 20v-7"/><path d="M22 20H2"/>',
    users: '<circle cx="9" cy="8" r="3.5"/><path d="M2.5 20a6.5 6.5 0 0 1 13 0"/><path d="M16 4.6a3.5 3.5 0 0 1 0 6.8"/><path d="M18.5 14.2A6.5 6.5 0 0 1 21.5 20"/>',
    split: '<circle cx="6" cy="5" r="2.5"/><circle cx="18" cy="5" r="2.5"/><circle cx="12" cy="19" r="2.5"/><path d="M8 5h8M12 6.5V16.5M6 7.5v6a2 2 0 0 0 2 2h2"/>',
    gear: '<circle cx="12" cy="12" r="3"/><path d="M12 2.5v2.2M12 19.3v2.2M4.9 4.9l1.6 1.6M17.5 17.5l1.6 1.6M2.5 12h2.2M19.3 12h2.2M4.9 19.1l1.6-1.6M17.5 6.5l1.6-1.6"/>',
    tag: '<path d="M3 11.5V4a1 1 0 0 1 1-1h7.5L20 11.5a2 2 0 0 1 0 2.8l-5.7 5.7a2 2 0 0 1-2.8 0z"/><circle cx="8" cy="8" r="1.4"/>',
    clock: '<circle cx="12" cy="12" r="9"/><path d="M12 7v5l3.5 2"/>',
    bell: '<path d="M18 8a6 6 0 0 0-12 0c0 7-3 7-3 9h18c0-2-3-2-3-9"/><path d="M10 21a2 2 0 0 0 4 0"/>',
    bolt: '<path d="M13 2 4 14h6l-1 8 9-12h-6z"/>',
    x: '<path d="M6 6l12 12M18 6 6 18"/>',
    plus: '<path d="M12 5v14M5 12h14"/>',
    dots: '<circle cx="5" cy="12" r="1.6"/><circle cx="12" cy="12" r="1.6"/><circle cx="19" cy="12" r="1.6"/>',
    refresh: '<path d="M20 11A8 8 0 1 0 18.4 16"/><path d="M20 5v6h-6"/>',
    power: '<path d="M12 2v9"/><path d="M6.3 5.5a8 8 0 1 0 11.4 0"/>',
    eye: '<path d="M2 12s3.5-6.5 10-6.5S22 12 22 12s-3.5 6.5-10 6.5S2 12 2 12z"/><circle cx="12" cy="12" r="3"/>',
    star: '<path d="M12 3l2.7 5.6 6.1.9-4.4 4.3 1 6.1-5.4-2.9-5.4 2.9 1-6.1L3.2 9.5l6.1-.9z"/>',
    check: '<path d="M5 12.5 10 17.5 19 7"/>',
    alert: '<path d="M12 3 2.5 20h19z"/><path d="M12 10v4.5"/><circle cx="12" cy="17" r="1"/>',
    search: '<circle cx="11" cy="11" r="7"/><path d="m20 20-3.8-3.8"/>',
    menu: '<path d="M4 6h16M4 12h16M4 18h16"/>',
    copy: '<rect x="9" y="9" width="11" height="11" rx="2"/><path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"/>',
    eyeoff: '<path d="M4 4l16 16"/><path d="M10.6 5.3A10.3 10.3 0 0 1 12 5c6.5 0 10 6.5 10 6.5a17.5 17.5 0 0 1-3.4 4"/><path d="M6.3 7.5A17.4 17.4 0 0 0 2 11.5S5.5 18 12 18a9.8 9.8 0 0 0 3.9-.9"/>',
    download: '<path d="M12 3v12"/><path d="M7 10l5 5 5-5"/><path d="M4 21h16"/>',
    drag: '<circle cx="9" cy="6" r="1.3"/><circle cx="15" cy="6" r="1.3"/><circle cx="9" cy="12" r="1.3"/><circle cx="15" cy="12" r="1.3"/><circle cx="9" cy="18" r="1.3"/><circle cx="15" cy="18" r="1.3"/>',
    pause: '<rect x="6" y="4" width="4" height="16" rx="1.5"/><rect x="14" y="4" width="4" height="16" rx="1.5"/>',
    play: '<path d="M7 4.5v15l12-7.5z"/>',
    edit: '<path d="M12 20h9"/><path d="M16.5 3.5a2.1 2.1 0 0 1 3 3L8 18l-4 1 1-4z"/>',
    trash: '<path d="M3 6h18"/><path d="M8 6V4a1 1 0 0 1 1-1h6a1 1 0 0 1 1 1v2"/><path d="M19 6l-1 14a2 2 0 0 1-2 2H8a2 2 0 0 1-2-2L5 6"/><path d="M10 11v6M14 11v6"/>',
    compress: '<path d="M4 8h16"/><path d="M4 16h16"/><path d="m8 4-2 4-2-4"/><path d="m16 20 2-4 2 4"/>',
    'chevron-up': '<path d="m6 14 6-6 6 6"/>',
    'chevron-down': '<path d="m6 10 6 6 6-6"/>',
    infinity: '<path d="M6 8.5c-2.2 0-3.5 1.6-3.5 3.5S3.8 15.5 6 15.5c3.5 0 4.5-7 8-7 2.2 0 3.5 1.6 3.5 3.5S16.2 15.5 14 15.5c-3.5 0-4.5-7-8-7z"/>',
    route: '<circle cx="6" cy="19" r="2.5"/><circle cx="18" cy="5" r="2.5"/><path d="M8.5 19H14a4 4 0 0 0 0-8H10a4 4 0 0 1 0-8h5.5"/>',
    network: '<rect x="3" y="3" width="7" height="7" rx="1.5"/><rect x="14" y="14" width="7" height="7" rx="1.5"/><path d="M6.5 10v1a3 3 0 0 0 3 3h4a3 3 0 0 1 3 3v1"/><path d="M9.5 17.5a3 3 0 1 1-2 0"/>',
    shield: '<path d="M12 3 4.5 7v5c0 4.2 2.7 7.9 7.5 9 4.8-1.1 7.5-4.8 7.5-9V7z"/>',
    layers: '<path d="M12 3 3 8l9 5 9-5z"/><path d="M3 13l9 5 9-5"/><path d="M3 18l9 5 9-5"/>',
    upload: '<path d="M12 15V3"/><path d="M7 8l5-5 5 5"/><path d="M4 21h16"/>'
  };

  window.ICONS = PATHS;

  // icon(name, size) → full SVG markup, currentColor stroke.
  window.icon = function (name, size) {
    var p = PATHS[name] || PATHS.alert;
    var s = size || 20;
    return '<svg class="icon" width="' + s + '" height="' + s + '" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">' + p + '</svg>';
  };
})();

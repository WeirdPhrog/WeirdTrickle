import { mount } from "svelte";

import "./app.css";
import "./assets/fonts.css";

import App from "./App.svelte";

import { initOverlayScrollbar } from "./utils/overlay-scrollbar";

mount(App, { target: document.getElementById("app")! });

initOverlayScrollbar({
  targetSelector:
    "[data-tabs-content][data-state='active'] .group-list, [data-tabs-content][data-state='active'] .subscription-list",
});

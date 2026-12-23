// Links between the administration pages.
import { A } from "@solidjs/router";
import type { Component } from "solid-js";

const AdminNav: Component = () => (
  <nav class="admin-nav" aria-label="Administration">
    <A href="/admin/access">Access</A>
    <A href="/admin/categories">Categories</A>
  </nav>
);

export default AdminNav;

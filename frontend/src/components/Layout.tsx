import { Link, Outlet } from "react-router-dom";

/**
 * Shared page shell: a small nav bar plus the routed page content.
 */
export default function Layout() {
  return (
    <div className="app-shell">
      <nav className="app-nav">
        <Link to="/">Upload</Link>
        <Link to="/documents">Documents</Link>
        <Link to="/ask">Ask</Link>
      </nav>
      <Outlet />
    </div>
  );
}
